// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"sync"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/assert"
)

func withFakeInhibitor(t *testing.T, closedFds *[]int) {
	t.Helper()
	originalFn := inhibitorFn
	originalCloseFn := closeInhibitFd
	t.Cleanup(func() {
		inhibitorFn = originalFn
		closeInhibitFd = originalCloseFn
		sharedInhibitRef = 0
		sharedInhibitFd = -1
	})

	inhibitorFn = func(what, who, why string) (dbus.UnixFD, error) {
		return dbus.UnixFD(42), nil
	}
	closeInhibitFd = func(fd dbus.UnixFD) error {
		*closedFds = append(*closedFds, int(fd))
		return nil
	}
}

func TestSharedInhibitAcquireAndRelease(t *testing.T) {
	originalFn := inhibitorFn
	originalCloseFn := closeInhibitFd
	defer func() {
		inhibitorFn = originalFn
		closeInhibitFd = originalCloseFn
		sharedInhibitRef = 0
		sharedInhibitFd = -1
	}()

	var closedFds []int
	inhibitorFn = func(what, who, why string) (dbus.UnixFD, error) {
		return dbus.UnixFD(42), nil
	}
	closeInhibitFd = func(fd dbus.UnixFD) error {
		closedFds = append(closedFds, int(fd))
		return nil
	}

	fd, err := sharedInhibitAcquire("test reason")
	assert.NoError(t, err)
	assert.Equal(t, dbus.UnixFD(42), fd)
	assert.Equal(t, 1, sharedInhibitRef)

	fd2, err := sharedInhibitAcquire("test reason 2")
	assert.NoError(t, err)
	assert.Equal(t, dbus.UnixFD(42), fd2)
	assert.Equal(t, 2, sharedInhibitRef)

	err = sharedInhibitRelease()
	assert.NoError(t, err)
	assert.Equal(t, 1, sharedInhibitRef)

	err = sharedInhibitRelease()
	assert.NoError(t, err)
	assert.Equal(t, 0, sharedInhibitRef)
	assert.Equal(t, dbus.UnixFD(-1), sharedInhibitFd)
	assert.Equal(t, []int{42}, closedFds)
}

func TestSharedInhibitAcquireFailure(t *testing.T) {
	originalFn := inhibitorFn
	originalCloseFn := closeInhibitFd
	defer func() {
		inhibitorFn = originalFn
		closeInhibitFd = originalCloseFn
		sharedInhibitRef = 0
		sharedInhibitFd = -1
	}()

	inhibitorFn = func(what, who, why string) (dbus.UnixFD, error) {
		return 0, assert.AnError
	}

	fd, err := sharedInhibitAcquire("test")
	assert.Error(t, err)
	assert.Equal(t, dbus.UnixFD(0), fd)
	assert.Equal(t, 0, sharedInhibitRef)
}

func TestSharedInhibitReleaseNoRef(t *testing.T) {
	originalRef := sharedInhibitRef
	originalFd := sharedInhibitFd
	defer func() {
		sharedInhibitRef = originalRef
		sharedInhibitFd = originalFd
	}()

	sharedInhibitRef = 0
	sharedInhibitFd = -1
	err := sharedInhibitRelease()
	assert.NoError(t, err)
}

func TestUpdateSystemOnChanging(t *testing.T) {
	originalFn := inhibitorFn
	originalCloseFn := closeInhibitFd
	defer func() {
		inhibitorFn = originalFn
		closeInhibitFd = originalCloseFn
		sharedInhibitRef = 0
		sharedInhibitFd = -1
	}()

	var capturedWhy string
	var closedFd dbus.UnixFD
	inhibitorFn = func(what, who, why string) (dbus.UnixFD, error) {
		capturedWhy = why
		return dbus.UnixFD(42), nil
	}
	closeInhibitFd = func(fd dbus.UnixFD) error {
		closedFd = fd
		return nil
	}

	m := &Manager{inhibitFd: -1}

	// Acquire: install-like job selects the "Installing updates..." reason.
	m.updateSystemOnChanging(true, true)
	assert.Equal(t, dbus.UnixFD(42), m.inhibitFd)
	assert.Contains(t, capturedWhy, "Installing updates")

	// Repeat acquire while already inhibited is a no-op.
	capturedWhy = ""
	m.updateSystemOnChanging(true, false)
	assert.Empty(t, capturedWhy)
	assert.Equal(t, dbus.UnixFD(42), m.inhibitFd)

	// Release closes the fd and resets to -1.
	m.updateSystemOnChanging(false, false)
	assert.Equal(t, dbus.UnixFD(-1), m.inhibitFd)
	assert.Equal(t, dbus.UnixFD(42), closedFd)

	// Repeat release is a no-op.
	closedFd = -1
	m.updateSystemOnChanging(false, false)
	assert.Equal(t, dbus.UnixFD(-1), closedFd)
}

func TestUpdateSystemOnChangingTaskReason(t *testing.T) {
	originalFn := inhibitorFn
	originalCloseFn := closeInhibitFd
	defer func() {
		inhibitorFn = originalFn
		closeInhibitFd = originalCloseFn
		sharedInhibitRef = 0
		sharedInhibitFd = -1
	}()

	var capturedWhy string
	inhibitorFn = func(what, who, why string) (dbus.UnixFD, error) {
		capturedWhy = why
		return dbus.UnixFD(42), nil
	}
	closeInhibitFd = func(fd dbus.UnixFD) error { return nil }

	m := &Manager{inhibitFd: -1}
	m.updateSystemOnChanging(true, false)
	assert.Contains(t, capturedWhy, "Tasks are running")
}

func TestInhibitGuardAcquireRelease(t *testing.T) {
	var closedFds []int
	withFakeInhibitor(t, &closedFds)

	g := newInhibitGuard("test")
	g.acquire()
	assert.Equal(t, 1, sharedInhibitRef)

	// 重复 acquire 不会重复获取
	g.acquire()
	assert.Equal(t, 1, sharedInhibitRef)

	g.release()
	assert.Equal(t, 0, sharedInhibitRef)
	assert.Equal(t, []int{42}, closedFds)

	// 重复 release 无副作用
	g.release()
	assert.Equal(t, 0, sharedInhibitRef)
}

// pre-hook 中 job 被取消时，release 可能先于 acquire 到达，
// 此时迟到的 acquire 必须被忽略，避免抑制泄漏。
func TestInhibitGuardReleaseBeforeAcquire(t *testing.T) {
	var closedFds []int
	withFakeInhibitor(t, &closedFds)

	g := newInhibitGuard("test")
	g.release()
	assert.Equal(t, 0, sharedInhibitRef)

	g.acquire()
	assert.Equal(t, 0, sharedInhibitRef)
	assert.Empty(t, closedFds)
}

func TestInhibitGuardResetAllowsAcquireAgain(t *testing.T) {
	var closedFds []int
	withFakeInhibitor(t, &closedFds)

	g := newInhibitGuard("test")
	g.acquire()
	g.release()
	assert.Equal(t, 0, sharedInhibitRef)

	// 重试/继续时重新开始一轮流程
	g.reset()
	g.acquire()
	assert.Equal(t, 1, sharedInhibitRef)

	g.release()
	assert.Equal(t, 0, sharedInhibitRef)
}

func TestInhibitGuardConcurrentAcquireRelease(t *testing.T) {
	var closedFds []int
	withFakeInhibitor(t, &closedFds)

	g := newInhibitGuard("test")
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			g.acquire()
		}()
		go func() {
			defer wg.Done()
			g.release()
		}()
	}
	wg.Wait()

	// release 一旦执行，本轮后续 acquire 都会被忽略，最终不会持有抑制。
	assert.Equal(t, 0, sharedInhibitRef)
	assert.LessOrEqual(t, len(closedFds), 1)
}
