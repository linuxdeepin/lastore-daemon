// SPDX-FileCopyrightText: 2018 - 2022 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	ofdbus "github.com/linuxdeepin/go-dbus-factory/system/org.freedesktop.dbus"
	"github.com/linuxdeepin/go-lib/keyfile"
	"github.com/linuxdeepin/go-lib/strv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestInitTrustedCallerUIDs(t *testing.T) {
	oldLookup := lookupUserByName
	lookupUserByName = func(name string) (uint32, error) {
		if name == lightdmUserName {
			return 620, nil
		}
		return 0, errors.New("unexpected user")
	}
	defer func() {
		lookupUserByName = oldLookup
	}()

	uids := initTrustedCallerUIDs()
	_, ok := uids[620]
	assert.True(t, ok)
}

func TestIsTrustedSender(t *testing.T) {
	m := &Manager{
		trustedCallerUIDs:    map[uint32]struct{}{620: {}},
		allowCallServiceList: strv.Strv{":1.20"},
	}

	assert.True(t, m.isTrustedSender(0, ":1.1"))
	assert.True(t, m.isTrustedSender(620, ":1.2"))
	assert.True(t, m.isTrustedSender(1000, ":1.20"))
	assert.False(t, m.isTrustedSender(1000, ":1.21"))
}

func TestSetAllowCallerPersistsRuntimeState(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.42").Return(":1.42", nil)
	sysBus.MockInterfaceDbusIfc.On("GetId", dbus.Flags(0)).Return("bus-id-1", nil)

	m := &Manager{
		service:       newTestService(),
		sysDBusDaemon: sysBus,
	}

	busErr := m.SetAllowCaller(":1.42")
	assert.Nil(t, busErr)
	assert.Equal(t, strv.Strv{":1.42"}, m.allowCallServiceList)

	kf := keyfile.NewKeyFile()
	assert.NoError(t, kf.LoadFromFile(allowCallerStateFile))

	busID, err := kf.GetString("AuthState", "BusId")
	assert.NoError(t, err)
	assert.Equal(t, "bus-id-1", busID)

	callers, err := kf.GetStringList("AuthState", callerKey)
	assert.NoError(t, err)
	assert.Equal(t, []string{":1.42"}, callers)

	sysBus.MockInterfaceDbusIfc.AssertExpectations(t)
}

func TestSetAllowCallerRejectsNameWithoutOwner(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.404").Return("", errors.New("name has no owner"))

	m := &Manager{
		service:       newTestService(),
		sysDBusDaemon: sysBus,
	}

	busErr := m.SetAllowCaller(":1.404")
	assert.NotNil(t, busErr)
	assert.Empty(t, m.allowCallServiceList)

	_, err := os.Stat(allowCallerStateFile)
	assert.True(t, os.IsNotExist(err))

	sysBus.MockInterfaceDbusIfc.AssertExpectations(t)
}

func TestLoadAllowCallerFiltersStaleRuntimeState(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	kf := keyfile.NewKeyFile()
	kf.SetString("AuthState", "BusId", "bus-id-1")
	kf.SetStringList("AuthState", callerKey, []string{":1.8", ":1.9"})
	assert.NoError(t, kf.SaveToFile(allowCallerStateFile))

	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetId", dbus.Flags(0)).Return("bus-id-1", nil)
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.8").Return(":1.8", nil)
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.9").Return("", errors.New("name has no owner"))

	m := &Manager{
		sysDBusDaemon: sysBus,
	}

	m.loadAllowCaller()
	assert.Equal(t, strv.Strv{":1.8"}, m.allowCallServiceList)

	kf = keyfile.NewKeyFile()
	assert.NoError(t, kf.LoadFromFile(allowCallerStateFile))
	callers, err := kf.GetStringList("AuthState", callerKey)
	assert.NoError(t, err)
	assert.Equal(t, []string{":1.8"}, callers)

	sysBus.MockInterfaceDbusIfc.AssertExpectations(t)
}

func TestLoadAllowCallerDropsRuntimeStateAfterBusRestart(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	kf := keyfile.NewKeyFile()
	kf.SetString("AuthState", "BusId", "bus-id-old")
	kf.SetStringList("AuthState", callerKey, []string{":1.10"})
	assert.NoError(t, kf.SaveToFile(allowCallerStateFile))

	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetId", dbus.Flags(0)).Return("bus-id-new", nil)

	m := &Manager{
		sysDBusDaemon: sysBus,
	}

	m.loadAllowCaller()
	assert.Empty(t, m.allowCallServiceList)
	_, err := os.Stat(allowCallerStateFile)
	assert.True(t, os.IsNotExist(err))

	sysBus.MockInterfaceDbusIfc.AssertExpectations(t)
}

func TestRemoveAllowCallerPersistsRuntimeState(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetId", dbus.Flags(0)).Return("bus-id-1", nil)

	m := &Manager{
		sysDBusDaemon:        sysBus,
		allowCallServiceList: strv.Strv{":1.12", ":1.13"},
	}

	kf := keyfile.NewKeyFile()
	kf.SetString("AuthState", "BusId", "bus-id-1")
	kf.SetStringList("AuthState", callerKey, []string{":1.12", ":1.13"})
	assert.NoError(t, os.MkdirAll(filepath.Dir(allowCallerStateFile), 0755))
	assert.NoError(t, kf.SaveToFile(allowCallerStateFile))

	m.removeAllowCaller(":1.12")
	assert.Equal(t, strv.Strv{":1.13"}, m.allowCallServiceList)

	kf = keyfile.NewKeyFile()
	assert.NoError(t, kf.LoadFromFile(allowCallerStateFile))
	callers, err := kf.GetStringList("AuthState", callerKey)
	assert.NoError(t, err)
	assert.Equal(t, []string{":1.13"}, callers)

	sysBus.MockInterfaceDbusIfc.AssertExpectations(t)
}

func TestInitTrustedCallerUIDs_Error(t *testing.T) {
	oldLookup := lookupUserByName
	lookupUserByName = func(name string) (uint32, error) {
		return 0, errors.New("no such user")
	}
	defer func() {
		lookupUserByName = oldLookup
	}()

	uids := initTrustedCallerUIDs()
	assert.Empty(t, uids)
}

func TestReadAllowCallerState_NotExist(t *testing.T) {
	state, err := readAllowCallerState(filepath.Join(t.TempDir(), "no-such-file.ini"))
	assert.NoError(t, err)
	assert.Nil(t, state)
}

func TestReadAllowCallerState_Malformed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allow-callers.ini")
	assert.NoError(t, os.WriteFile(path, []byte("this is not a keyfile"), 0644))
	state, err := readAllowCallerState(path)
	assert.Error(t, err)
	assert.Nil(t, state)
}

func TestReadAllowCallerState_Valid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allow-callers.ini")
	kf := keyfile.NewKeyFile()
	kf.SetString(allowCallerStateSection, allowCallerBusIDKey, "bus-id-1")
	kf.SetStringList(allowCallerStateSection, callerKey, []string{":1.1", "", ":1.1", ":1.2"})
	assert.NoError(t, kf.SaveToFile(path))

	state, err := readAllowCallerState(path)
	assert.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, "bus-id-1", state.BusID)
	assert.Equal(t, strv.Strv{":1.1", ":1.2"}, state.Callers)
}

func TestReadAllowCallerState_MissingCallerList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allow-callers.ini")
	kf := keyfile.NewKeyFile()
	kf.SetString(allowCallerStateSection, allowCallerBusIDKey, "bus-id-1")
	assert.NoError(t, kf.SaveToFile(path))

	state, err := readAllowCallerState(path)
	assert.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, "bus-id-1", state.BusID)
	assert.Empty(t, state.Callers)
}

func TestPersistAllowCallerState_EmptyRemovesFile(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	assert.NoError(t, os.WriteFile(allowCallerStateFile, []byte("x"), 0644))
	m := &Manager{}
	assert.NoError(t, m.persistAllowCallerState(strv.Strv{}))
	_, err := os.Stat(allowCallerStateFile)
	assert.True(t, os.IsNotExist(err))
}

func TestPersistAllowCallerState_NilBusError(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	m := &Manager{}
	err := m.persistAllowCallerState(strv.Strv{":1.1"})
	assert.Error(t, err)
}

func TestAddAllowCaller_NotUniqueName(t *testing.T) {
	m := &Manager{}
	err := m.addAllowCaller("abc")
	assert.Error(t, err)
}

func TestAddAllowCaller_NilBus(t *testing.T) {
	m := &Manager{}
	err := m.addAllowCaller(":1.1")
	assert.Error(t, err)
}

func TestAddAllowCaller_GetNameOwnerError(t *testing.T) {
	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.1").Return("", errors.New("no such name"))
	m := &Manager{sysDBusDaemon: sysBus}

	err := m.addAllowCaller(":1.1")
	assert.Error(t, err)
	sysBus.MockInterfaceDbusIfc.AssertExpectations(t)
}

func TestAddAllowCaller_OwnerMismatch(t *testing.T) {
	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.1").Return(":1.2", nil)
	m := &Manager{sysDBusDaemon: sysBus}

	err := m.addAllowCaller(":1.1")
	assert.Error(t, err)
	sysBus.MockInterfaceDbusIfc.AssertExpectations(t)
}

func TestLoadAllowCaller_ReadError(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	assert.NoError(t, os.WriteFile(allowCallerStateFile, []byte("not a keyfile"), 0644))
	m := &Manager{sysDBusDaemon: &ofdbus.MockDBus{}}
	m.loadAllowCaller()
	assert.Empty(t, m.allowCallServiceList)
}

func TestLoadAllowCaller_NilBusError(t *testing.T) {
	oldPath := allowCallerStateFile
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
	}()

	kf := keyfile.NewKeyFile()
	kf.SetString(allowCallerStateSection, allowCallerBusIDKey, "bus-id-1")
	kf.SetStringList(allowCallerStateSection, callerKey, []string{":1.1"})
	assert.NoError(t, kf.SaveToFile(allowCallerStateFile))

	m := &Manager{}
	m.loadAllowCaller()
	assert.Empty(t, m.allowCallServiceList)
}

func TestRemoveAllowCaller_NotPresent(t *testing.T) {
	m := &Manager{
		allowCallServiceList: strv.Strv{":1.1"},
	}
	m.removeAllowCaller(":1.99")
	assert.Equal(t, strv.Strv{":1.1"}, m.allowCallServiceList)
}

// 并发 SetAllowCaller 时，状态修改、快照和落盘必须在同一把锁内完成，
// 否则较早的旧快照后写会覆盖刚加入的调用方。
// 通过 allowCallerSnapshotHook 强制制造“先拍快照的请求后落盘”的交错：
// 如果状态锁没有覆盖快照与落盘，后一个请求会在第一个请求仍停在 hook 时
// 到达内存快照并先完成持久化，第一个请求随后落盘旧快照就会把它覆盖掉。
func TestConcurrentSetAllowCallerPersistsAllEntries(t *testing.T) {
	oldPath := allowCallerStateFile
	oldHook := allowCallerSnapshotHook
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	defer func() {
		allowCallerStateFile = oldPath
		allowCallerSnapshotHook = oldHook
	}()

	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetId", dbus.Flags(0)).Return("bus-id-1", nil)
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.100").Return(":1.100", nil)
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.101").Return(":1.101", nil)

	firstAtHook := make(chan struct{})
	secondAtHook := make(chan struct{})
	releaseFirst := make(chan struct{})
	var hookMu sync.Mutex
	hookCount := 0
	allowCallerSnapshotHook = func() {
		hookMu.Lock()
		n := hookCount
		hookCount++
		hookMu.Unlock()
		switch n {
		case 0:
			close(firstAtHook)
			<-releaseFirst
		case 1:
			close(secondAtHook)
		}
	}

	m := &Manager{
		service:       newTestService(),
		sysDBusDaemon: sysBus,
	}
	firstDone := make(chan *dbus.Error, 1)
	first := func() {
		firstDone <- m.SetAllowCaller(":1.100")
	}
	go first()
	select {
	case <-firstAtHook:
	case <-time.After(time.Second):
		close(releaseFirst)
		t.Fatal("first SetAllowCaller did not reach snapshot hook")
	}

	secondDone := make(chan *dbus.Error, 1)
	go func() {
		secondDone <- m.SetAllowCaller(":1.101")
	}()

	select {
	case <-secondAtHook:
		// 回归路径：第二个请求在第一个请求持锁/未落盘时到达快照。
		// 让第二个请求先完成持久化，再放行第一个请求，模拟旧快照最后写入。
		assert.Nil(t, <-secondDone)
		close(releaseFirst)
		assert.Nil(t, <-firstDone)
	case <-time.After(200 * time.Millisecond):
		// 正确路径：第一个请求持有 allowCallerStateMu，第二个请求被串行化。
		close(releaseFirst)
		assert.Nil(t, <-firstDone)
		assert.Nil(t, <-secondDone)
	}

	names := []string{":1.100", ":1.101"}
	kf := keyfile.NewKeyFile()
	require.NoError(t, kf.LoadFromFile(allowCallerStateFile))
	callers, err := kf.GetStringList(allowCallerStateSection, callerKey)
	require.NoError(t, err)
	assert.ElementsMatch(t, names, callers)

	m.PropsMu.RLock()
	memCallers := append(strv.Strv(nil), m.allowCallServiceList...)
	m.PropsMu.RUnlock()
	assert.ElementsMatch(t, names, []string(memCallers))
}

func TestLoadAllowCallerReleasesStateLockDuringLookup(t *testing.T) {
	oldPath := allowCallerStateFile
	oldTimeout := allowCallerBusLookupTimeout
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	allowCallerBusLookupTimeout = 5 * time.Second
	defer func() {
		allowCallerStateFile = oldPath
		allowCallerBusLookupTimeout = oldTimeout
	}()

	kf := keyfile.NewKeyFile()
	kf.SetString(allowCallerStateSection, allowCallerBusIDKey, "bus-id-1")
	kf.SetStringList(allowCallerStateSection, callerKey, []string{":1.8"})
	require.NoError(t, kf.SaveToFile(allowCallerStateFile))

	started := make(chan struct{})
	release := make(chan struct{})
	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetId", dbus.Flags(0)).Return("bus-id-1", nil)
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.8").
		Run(func(mock.Arguments) {
			close(started)
			<-release
		}).Return(":1.8", nil)
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.9").Return(":1.9", nil)

	m := &Manager{sysDBusDaemon: sysBus}
	loaded := make(chan struct{})
	go func() {
		m.loadAllowCaller()
		close(loaded)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("GetNameOwner lookup did not start")
	}

	// 查询阻塞期间 allowCallerStateMu 必须可用，addAllowCaller 不能被卡住。
	added := make(chan error, 1)
	go func() {
		added <- m.addAllowCaller(":1.9")
	}()
	timedOut := false
	select {
	case err := <-added:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		timedOut = true
	}

	close(release)
	select {
	case <-loaded:
	case <-time.After(time.Second):
		t.Fatal("loadAllowCaller did not return after lookup finished")
	}
	if timedOut {
		<-added
		t.Fatal("addAllowCaller blocked while loadAllowCaller lookup was in progress")
	}

	m.PropsMu.RLock()
	got := append(strv.Strv(nil), m.allowCallServiceList...)
	m.PropsMu.RUnlock()
	assert.ElementsMatch(t, []string{":1.8", ":1.9"}, []string(got))

	kf = keyfile.NewKeyFile()
	require.NoError(t, kf.LoadFromFile(allowCallerStateFile))
	callers, err := kf.GetStringList(allowCallerStateSection, callerKey)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{":1.8", ":1.9"}, callers)
}

func TestLoadAllowCallerBusLookupTimesOut(t *testing.T) {
	oldPath := allowCallerStateFile
	oldTimeout := allowCallerBusLookupTimeout
	allowCallerStateFile = filepath.Join(t.TempDir(), "allow-callers.ini")
	allowCallerBusLookupTimeout = 50 * time.Millisecond
	defer func() {
		allowCallerStateFile = oldPath
		allowCallerBusLookupTimeout = oldTimeout
	}()

	kf := keyfile.NewKeyFile()
	kf.SetString(allowCallerStateSection, allowCallerBusIDKey, "bus-id-1")
	kf.SetStringList(allowCallerStateSection, callerKey, []string{":1.8"})
	require.NoError(t, kf.SaveToFile(allowCallerStateFile))

	block := make(chan struct{})
	defer close(block)
	sysBus := &ofdbus.MockDBus{}
	sysBus.MockInterfaceDbusIfc.On("GetId", dbus.Flags(0)).Return("bus-id-1", nil)
	sysBus.MockInterfaceDbusIfc.On("GetNameOwner", dbus.Flags(0), ":1.8").
		Run(func(mock.Arguments) {
			<-block
		}).Return(":1.8", nil)

	m := &Manager{sysDBusDaemon: sysBus}
	start := time.Now()
	m.loadAllowCaller()
	assert.Less(t, time.Since(start), time.Second)
	assert.Empty(t, m.allowCallServiceList)
}
