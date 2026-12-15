// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/linuxdeepin/lastore-daemon/src/internal/config"
	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadCacheJobNoFile(t *testing.T) {
	// /run/lastore/lastoreJobCache.json is absent in a fresh test env; hits the
	// os.ReadFile error early-return.
	(&Manager{}).loadCacheJob()
}

func TestLoadCacheJobInvalidJSON(t *testing.T) {
	orig := lastoreJobCacheJson
	lastoreJobCacheJson = filepath.Join(t.TempDir(), "lastoreJobCache.json")
	t.Cleanup(func() { lastoreJobCacheJson = orig })
	require.NoError(t, os.WriteFile(lastoreJobCacheJson, []byte("{bad"), 0600))
	m := &Manager{service: newTestService(), jobManager: newTestJobManager()}
	m.loadCacheJob()
}

func TestLoadCacheJobFailedStatus(t *testing.T) {
	orig := lastoreJobCacheJson
	lastoreJobCacheJson = filepath.Join(t.TempDir(), "lastoreJobCache.json")
	t.Cleanup(func() { lastoreJobCacheJson = orig })

	jobs := []*JobContent{{
		Id:        "job-failed-1",
		Name:      "test",
		Type:      system.UpdateJobType,
		Status:    system.FailedStatus,
		QueueName: LockQueue,
		Environ:   map[string]string{},
	}}
	data, err := json.Marshal(jobs)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(lastoreJobCacheJson, data, 0600))

	jm := newTestJobManager()
	m := &Manager{service: newTestService(), jobManager: jm}
	m.loadCacheJob()

	job := jm.findJobById("job-failed-1")
	require.NotNil(t, job)
	assert.Equal(t, system.FailedStatus, job.Status)
}

func TestLoadCacheJobDefaultStatus(t *testing.T) {
	orig := lastoreJobCacheJson
	lastoreJobCacheJson = filepath.Join(t.TempDir(), "lastoreJobCache.json")
	t.Cleanup(func() { lastoreJobCacheJson = orig })

	jobs := []*JobContent{{Id: "j", Name: "n", Status: system.SucceedStatus, QueueName: LockQueue}}
	data, _ := json.Marshal(jobs)
	require.NoError(t, os.WriteFile(lastoreJobCacheJson, data, 0600))

	m := &Manager{service: newTestService(), jobManager: newTestJobManager()}
	m.loadCacheJob() // SucceedStatus hits the default "continue" branch
}

func TestSaveCacheJob(t *testing.T) {
	(&Manager{}).saveCacheJob()
}

func TestLoadLastoreCache(t *testing.T) {
	// loadUpdateSourceOnce + loadAllowCaller both early-return when their
	// state files are absent.
	(&Manager{}).loadLastoreCache()
}

func TestSaveLastoreCache(t *testing.T) {
	m := &Manager{userAgents: newUserAgentMap()}
	m.saveLastoreCache()
}

func TestHandleOSSignal(t *testing.T) {
	m := &Manager{service: newTestService()}
	go m.handleOSSignal()
	// Give signal.Notify a chance to register before delivering SIGINT.
	time.Sleep(100 * time.Millisecond)
	_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	// Let the handler process the signal and call m.service.Quit().
	time.Sleep(50 * time.Millisecond)
}

func TestCanAutoQuitFalseWhileAllowCallerOpActive(t *testing.T) {
	gate := newAllowCallerDispatchGate()
	m := &Manager{config: config.NewConfig(""), allowCallerGate: gate}

	assert.True(t, gate.onIncomingSetAllowCaller())
	assert.False(t, m.canAutoQuit())

	gate.setAllowCallerDone()
	assert.True(t, m.canAutoQuit())
	// 自动退出提交后，新的 SetAllowCaller 分发必须被阻断。
	assert.False(t, gate.onIncomingSetAllowCaller())
}

func TestCanAutoQuitFalseWhileRemoveCallerActive(t *testing.T) {
	gate := newAllowCallerDispatchGate()
	m := &Manager{config: config.NewConfig(""), allowCallerGate: gate}

	assert.True(t, gate.beginRemoveCaller())
	assert.False(t, m.canAutoQuit())
	gate.endRemoveCaller()
	assert.True(t, m.canAutoQuit())
}

func TestAllowCallerGateInterceptsSetAllowCallerMessage(t *testing.T) {
	gate := newAllowCallerDispatchGate()
	msg := &dbus.Message{
		Type: dbus.TypeMethodCall,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldMember:    dbus.MakeVariant("SetAllowCaller"),
			dbus.FieldInterface: dbus.MakeVariant("org.deepin.dde.Lastore1.Manager"),
			dbus.FieldPath:      dbus.MakeVariant(dbus.ObjectPath("/org/deepin/dde/Lastore1")),
			dbus.FieldSignature: dbus.MakeVariant(dbus.SignatureOf("")),
		},
	}
	gate.intercept(msg)
	gate.mu.Lock()
	pending := gate.pendingSets
	gate.mu.Unlock()
	assert.Equal(t, 1, pending)
	gate.setAllowCallerDone()
	gate.mu.Lock()
	pending = gate.pendingSets
	gate.mu.Unlock()
	assert.Equal(t, 0, pending)

	// 参数签名不匹配的调用不会被 godbus 分发到 handler，不能计入 pending。
	badSig := &dbus.Message{
		Type: dbus.TypeMethodCall,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldMember:    dbus.MakeVariant("SetAllowCaller"),
			dbus.FieldInterface: dbus.MakeVariant("org.deepin.dde.Lastore1.Manager"),
			dbus.FieldPath:      dbus.MakeVariant(dbus.ObjectPath("/org/deepin/dde/Lastore1")),
			dbus.FieldSignature: dbus.MakeVariant(dbus.SignatureOf(1)),
		},
	}
	gate.intercept(badSig)
	gate.mu.Lock()
	pending = gate.pendingSets
	gate.mu.Unlock()
	assert.Equal(t, 0, pending)
}

func TestShutdownAllowCallerOpsWaitsForActiveOp(t *testing.T) {
	gate := newAllowCallerDispatchGate()
	m := &Manager{allowCallerGate: gate}
	require.True(t, gate.onIncomingSetAllowCaller())

	done := make(chan struct{})
	go func() {
		m.shutdownAllowCallerOps()
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("shutdownAllowCallerOps returned while allow-caller op was active")
	case <-time.After(50 * time.Millisecond):
	}

	gate.setAllowCallerDone()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("shutdownAllowCallerOps did not return after allow-caller op finished")
	}
}
