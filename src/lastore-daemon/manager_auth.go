// SPDX-FileCopyrightText: 2018 - 2022 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/linuxdeepin/go-lib/keyfile"
	"github.com/linuxdeepin/go-lib/strv"

	"github.com/linuxdeepin/lastore-daemon/src/internal/utils"
)

const (
	allowCallerStateSection = "AuthState"
	allowCallerBusIDKey     = "BusId"
	callerKey               = "AllowCallerList"
	lightdmUserName         = "lightdm"
)

var (
	// 允许调用者名单只保存在运行时目录，避免写入公共可写路径。
	allowCallerStateFile = "/run/lastore/allow-callers.ini"
	lookupUserByName     = func(name string) (uint32, error) {
		u, err := user.Lookup(name)
		if err != nil {
			return 0, err
		}

		uid, err := strconv.ParseUint(u.Uid, 10, 32)
		if err != nil {
			return 0, err
		}
		return uint32(uid), nil
	}
	// allowCallerBusLookupTimeout 限制启动校验 allow-caller 时对 system bus
	// 的同步查询总耗时，避免 bus 无响应时卡死 daemon 启动。
	allowCallerBusLookupTimeout = 3 * time.Second
	errAllowCallerBusTimeout    = errors.New("system bus lookup timed out")
)

// lookupBusString 在 timeout 内等待 fn 返回，超时返回错误；fn 阻塞时的
// goroutine 会在调用真正返回后退出，结果通过带缓冲 channel 丢弃，不会泄漏阻塞。
func lookupBusString(timeout time.Duration, fn func() (string, error)) (string, error) {
	if timeout <= 0 {
		return "", errAllowCallerBusTimeout
	}
	type result struct {
		value string
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		value, err := fn()
		ch <- result{value: value, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.value, res.err
	case <-timer.C:
		return "", fmt.Errorf("%w after %s", errAllowCallerBusTimeout, timeout)
	}
}

type allowCallerState struct {
	BusID   string
	Callers strv.Strv
}

var allowCallerStateMu sync.Mutex

// allowCallerSnapshotHook 是测试注入点：在内存状态更新后、落盘前调用。
var allowCallerSnapshotHook = func() {}

func isAllowCallerUniqueName(name string) bool {
	return strings.HasPrefix(name, ":")
}

func initTrustedCallerUIDs() map[uint32]struct{} {
	trustedUIDs := make(map[uint32]struct{})

	// greeter 这类特殊 uid 调用方不走 allow-caller 注册，直接按 uid 信任。
	uid, err := lookupUserByName(lightdmUserName)
	if err != nil {
		logger.Warning(err)
		return trustedUIDs
	}
	trustedUIDs[uid] = struct{}{}
	return trustedUIDs
}

func (m *Manager) isTrustedSender(uid uint32, sender dbus.Sender) bool {
	if uid == 0 {
		return true
	}
	if _, ok := m.trustedCallerUIDs[uid]; ok {
		return true
	}

	// loader 启动的前端通过 SetAllowCaller 记录到 unique name 白名单里。
	m.PropsMu.RLock()
	ok := m.allowCallServiceList.Contains(string(sender))
	m.PropsMu.RUnlock()
	return ok
}

func (m *Manager) getSystemBusID() (string, error) {
	if m.sysDBusDaemon == nil {
		return "", fmt.Errorf("system bus daemon is nil")
	}
	return m.sysDBusDaemon.GetId(dbus.Flags(0))
}

func readAllowCallerState(path string) (*allowCallerState, error) {
	_, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	kf := keyfile.NewKeyFile()
	err = kf.LoadFromFile(path)
	if err != nil {
		return nil, err
	}

	busID, err := kf.GetString(allowCallerStateSection, allowCallerBusIDKey)
	if err != nil {
		return nil, err
	}

	callers, err := kf.GetStringList(allowCallerStateSection, callerKey)
	if err != nil {
		if _, ok := err.(keyfile.KeyNotFoundError); !ok {
			return nil, err
		}
	}

	return &allowCallerState{
		BusID:   busID,
		Callers: strv.Strv(callers).FilterEmpty().Uniq(),
	}, nil
}

func (m *Manager) persistAllowCallerStateLocked(callers strv.Strv) error {
	callers = callers.FilterEmpty().Uniq()
	if len(callers) == 0 {
		err := os.Remove(allowCallerStateFile)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}

	busID, err := m.getSystemBusID()
	if err != nil {
		return err
	}

	err = os.MkdirAll(filepath.Dir(allowCallerStateFile), 0700)
	if err != nil {
		return err
	}

	kf := keyfile.NewKeyFile()
	kf.SetString(allowCallerStateSection, allowCallerBusIDKey, busID)
	kf.SetStringList(allowCallerStateSection, callerKey, callers)
	return utils.SaveKeyFileSecurely(allowCallerStateFile, kf, 0644)
}

func (m *Manager) persistAllowCallerState(callers strv.Strv) error {
	allowCallerStateMu.Lock()
	defer allowCallerStateMu.Unlock()
	return m.persistAllowCallerStateLocked(callers)
}

func (m *Manager) loadAllowCaller() {
	allowCallerStateMu.Lock()
	state, err := readAllowCallerState(allowCallerStateFile)
	allowCallerStateMu.Unlock()
	if err != nil {
		logger.Warning(err)
		return
	}
	if state == nil {
		return
	}

	currentBusID, err := lookupBusString(allowCallerBusLookupTimeout, m.getSystemBusID)
	if err != nil {
		logger.Warning(err)
		return
	}

	// unique name 只在当前 system bus 生命周期内有效，bus 变了就整体丢弃。
	if state.BusID != currentBusID {
		allowCallerStateMu.Lock()
		m.PropsMu.Lock()
		m.allowCallServiceList = nil
		m.PropsMu.Unlock()
		err = os.Remove(allowCallerStateFile)
		allowCallerStateMu.Unlock()
		if err != nil && !os.IsNotExist(err) {
			logger.Warning(err)
		}
		return
	}

	// 运行时文件里可能残留已断开的连接，启动时按当前 owner 重新过滤一次。
	// 查询期间不持 allowCallerStateMu，避免 system bus 慢/无响应阻塞
	// removeAllowCaller 等 allow-caller 状态更新。
	validCallers := make(strv.Strv, 0, len(state.Callers))
	deadline := time.Now().Add(allowCallerBusLookupTimeout)
	for _, name := range state.Callers {
		if !isAllowCallerUniqueName(name) {
			continue
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			logger.Warning("system bus lookup timed out during allow caller validation")
			break
		}
		callerName := name
		owner, err := lookupBusString(remaining, func() (string, error) {
			return m.sysDBusDaemon.GetNameOwner(dbus.Flags(0), callerName)
		})
		if err != nil {
			if errors.Is(err, errAllowCallerBusTimeout) {
				logger.Warning(err)
				break
			}
			continue
		}
		if owner == callerName {
			validCallers = append(validCallers, callerName)
		}
	}

	allowCallerStateMu.Lock()
	defer allowCallerStateMu.Unlock()

	// 应用前合并查询期间并发注册的新调用方，避免覆盖它们。
	m.PropsMu.RLock()
	currentCallers := append(strv.Strv(nil), m.allowCallServiceList...)
	m.PropsMu.RUnlock()
	for _, name := range currentCallers {
		if !validCallers.Contains(name) {
			validCallers = append(validCallers, name)
		}
	}

	m.PropsMu.Lock()
	m.allowCallServiceList = validCallers
	m.PropsMu.Unlock()

	if !validCallers.Equal(state.Callers) {
		err = m.persistAllowCallerStateLocked(validCallers)
		if err != nil {
			logger.Warning(err)
		}
	}
}

func (m *Manager) addAllowCaller(uniqueName string) error {
	if !isAllowCallerUniqueName(uniqueName) {
		return fmt.Errorf("%q is not a dbus unique name", uniqueName)
	}
	if m.sysDBusDaemon == nil {
		return fmt.Errorf("system bus daemon is nil")
	}
	// 受信任 daemon 允许代前端注册，但 unique name 必须是当前真实存在的连接。
	owner, err := m.sysDBusDaemon.GetNameOwner(dbus.Flags(0), uniqueName)
	if err != nil {
		return err
	}
	if owner != uniqueName {
		return fmt.Errorf("%q is not owned by current dbus connection", uniqueName)
	}

	allowCallerStateMu.Lock()
	defer allowCallerStateMu.Unlock()

	m.PropsMu.Lock()
	oldList := append(strv.Strv(nil), m.allowCallServiceList...)
	newList, _ := m.allowCallServiceList.Add(uniqueName)
	m.allowCallServiceList = newList
	snapshot := append(strv.Strv(nil), m.allowCallServiceList...)
	m.PropsMu.Unlock()

	allowCallerSnapshotHook()

	err = m.persistAllowCallerStateLocked(snapshot)
	if err != nil {
		m.PropsMu.Lock()
		m.allowCallServiceList = oldList
		m.PropsMu.Unlock()
		return err
	}
	return nil
}

func (m *Manager) removeAllowCaller(uniqueName string) {
	if gate := m.allowCallerGate; gate != nil {
		if !gate.beginRemoveCaller() {
			// 正在退出时不再处理新的注销；残留 unique name 会在下次启动
			// 按当前 owner 重新过滤。
			return
		}
		defer gate.endRemoveCaller()
	}

	allowCallerStateMu.Lock()
	defer allowCallerStateMu.Unlock()

	m.PropsMu.Lock()
	newList, removed := m.allowCallServiceList.Delete(uniqueName)
	if !removed {
		m.PropsMu.Unlock()
		return
	}
	m.allowCallServiceList = newList
	snapshot := append(strv.Strv(nil), m.allowCallServiceList...)
	m.PropsMu.Unlock()

	err := m.persistAllowCallerStateLocked(snapshot)
	if err != nil {
		logger.Warning(err)
	}
}
