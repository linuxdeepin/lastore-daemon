// SPDX-FileCopyrightText: 2018 - 2022 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"sync"
	"syscall"

	"github.com/godbus/dbus/v5"
	login1 "github.com/linuxdeepin/go-dbus-factory/system/org.freedesktop.login1"
)

var (
	sharedInhibitMu  sync.Mutex
	sharedInhibitRef int
	sharedInhibitFd  dbus.UnixFD = -1
)

var (
	inhibitorFn    = Inhibitor
	closeInhibitFd = func(fd dbus.UnixFD) error { return syscall.Close(int(fd)) }
)

func (m *Manager) updateSystemOnChanging(onChanging bool, isInstallLikeJob bool) {
	if onChanging && m.inhibitFd == -1 {
		var why string
		if isInstallLikeJob {
			why = Tr("Installing updates...")
		} else {
			why = Tr("Tasks are running...")
		}
		fd, err := sharedInhibitAcquire(why)
		if err != nil {
			logger.Infof("Prevent shutdown failed: err:%v\n", err)
			return
		}
		logger.Info("Prevent shutdown...")
		m.inhibitFd = fd
	} else if !onChanging && m.inhibitFd != -1 {
		err := sharedInhibitRelease()
		if err != nil {
			logger.Infof("Enable shutdown failed: err:%v\n", err)
		} else {
			logger.Info("Enable shutdown...")
		}
		m.inhibitFd = -1
	}
}

func sharedInhibitAcquire(why string) (dbus.UnixFD, error) {
	sharedInhibitMu.Lock()
	defer sharedInhibitMu.Unlock()

	if sharedInhibitRef == 0 {
		fd, err := inhibitorFn("shutdown:sleep", dbusServiceName, why)
		if err != nil {
			return 0, err
		}
		sharedInhibitFd = fd
	}
	sharedInhibitRef++
	return sharedInhibitFd, nil
}

func sharedInhibitRelease() error {
	sharedInhibitMu.Lock()
	defer sharedInhibitMu.Unlock()

	if sharedInhibitRef == 0 {
		return nil
	}
	sharedInhibitRef--
	if sharedInhibitRef != 0 {
		return nil
	}
	if sharedInhibitFd == -1 {
		return nil
	}
	fd := sharedInhibitFd
	sharedInhibitFd = -1
	return closeInhibitFd(fd)
}

func Inhibitor(what, who, why string) (dbus.UnixFD, error) {
	systemConn, err := dbus.SystemBus()
	if err != nil {
		return 0, err
	}
	m := login1.NewManager(systemConn)
	return m.Inhibit(0, what, who, why, "block")
}

// inhibitGuard 管理一次安装/检查流程中共享关机抑制的获取与释放。
//
// pre-hook 执行期间 PropsMu 会被释放，job 可能被 CleanJob/PauseJob 并发取消，
// 因此 acquire 和 release 的到达顺序无法保证。inhibitGuard 用状态机保证两者
// 以任意顺序到达时都不会泄漏共享抑制引用：
//   - release 先到：本轮标记为已释放，后续 acquire 被忽略；
//   - acquire 先到：后续 release 正常释放。
//
// 每次流程重新开始(状态迁移到 Ready)时调用 reset 回到初始状态。
type inhibitGuard struct {
	mu    sync.Mutex
	state inhibitGuardState
	why   string
}

type inhibitGuardState uint8

const (
	inhibitGuardIdle inhibitGuardState = iota
	inhibitGuardAcquired
	inhibitGuardReleased
)

func newInhibitGuard(why string) *inhibitGuard {
	return &inhibitGuard{why: why}
}

// reset 标记新一轮流程开始，允许重新获取关机抑制。
func (g *inhibitGuard) reset() {
	g.mu.Lock()
	g.state = inhibitGuardIdle
	g.mu.Unlock()
}

// acquire 获取关机抑制。若本轮已经释放过(release 先于 acquire 到达)，则忽略，
// 避免取消后仍然持有抑制导致无法关机。
func (g *inhibitGuard) acquire() {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.state != inhibitGuardIdle {
		logger.Infof("inhibit: ignore acquire, state:%v", g.state)
		return
	}
	if _, err := sharedInhibitAcquire(g.why); err != nil {
		logger.Infof("inhibit: prevent shutdown failed: %v", err)
		return
	}
	logger.Info("inhibit: prevent shutdown")
	g.state = inhibitGuardAcquired
}

// release 释放关机抑制。若尚未 acquire(例如 job 在 pre-hook 执行期间被取消)，
// 则标记本轮已释放，阻止之后才到达的 acquire。
func (g *inhibitGuard) release() {
	g.mu.Lock()
	defer g.mu.Unlock()

	switch g.state {
	case inhibitGuardReleased:
		return
	case inhibitGuardIdle:
		g.state = inhibitGuardReleased
		return
	case inhibitGuardAcquired:
		if err := sharedInhibitRelease(); err != nil {
			logger.Infof("inhibit: enable shutdown failed: %v", err)
			return
		}
		logger.Info("inhibit: enable shutdown")
		g.state = inhibitGuardReleased
	}
}
