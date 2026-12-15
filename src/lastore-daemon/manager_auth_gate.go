// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"sync"

	"github.com/godbus/dbus/v5"
)

const (
	allowCallerManagerInterface = "org.deepin.dde.Lastore1.Manager"
	allowCallerMethodName       = "SetAllowCaller"
	allowCallerObjectPath       = dbus.ObjectPath("/org/deepin/dde/Lastore1")
)

// allowCallerDispatchGate 在 D-Bus 读循环把方法调用交给 godbus 的
// `go handleCall` 之前记录 SetAllowCaller 请求，并在自动退出判定与关闭
// 过程中阻止新请求进入，同时等待已分发的请求完成白名单持久化。
//
// 不能在 handler 内部才计数：handler goroutine 可能已经由 godbus 分发但尚未
// 获得调度，此时 shutdown 若直接持有写锁并退出，会把这次注册直接丢掉。
type allowCallerDispatchGate struct {
	mu             sync.Mutex
	pendingSets    int // 已被读循环拦截、尚未执行完成的 SetAllowCaller 请求数
	activeRemovals int // 正在执行的 removeAllowCaller 数量
	shuttingDown   bool
	drainedCh      chan struct{}
}

func newAllowCallerDispatchGate() *allowCallerDispatchGate {
	return &allowCallerDispatchGate{}
}

func (g *allowCallerDispatchGate) intercept(msg *dbus.Message) {
	if msg == nil || msg.Type != dbus.TypeMethodCall {
		return
	}
	member, _ := msg.Headers[dbus.FieldMember].Value().(string)
	if member != allowCallerMethodName {
		return
	}
	iface, _ := msg.Headers[dbus.FieldInterface].Value().(string)
	if iface != "" && iface != allowCallerManagerInterface {
		return
	}
	path, _ := msg.Headers[dbus.FieldPath].Value().(dbus.ObjectPath)
	if path != allowCallerObjectPath {
		return
	}
	sig, _ := msg.Headers[dbus.FieldSignature].Value().(dbus.Signature)
	if sig.String() != "s" {
		return
	}

	if g.onIncomingSetAllowCaller() {
		return
	}
	// 自动退出已提交，不再把新请求交给 handler。阻断读循环而不是只计入
	// pending，确保 shutdown 不需要永久持有写锁来挡住新请求，也就不会让
	// 已经分发的 handler 永远等锁；进程会很快退出并释放总线连接。
	select {}
}

// onIncomingSetAllowCaller 记录一次即将分发的请求；若已经进入关闭流程则
// 返回 false，调用方不得再分发该请求。
func (g *allowCallerDispatchGate) onIncomingSetAllowCaller() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shuttingDown {
		return false
	}
	g.pendingSets++
	return true
}

func (g *allowCallerDispatchGate) setAllowCallerDone() {
	g.mu.Lock()
	if g.pendingSets > 0 {
		g.pendingSets--
	}
	g.notifyDrainedLocked()
	g.mu.Unlock()
}

func (g *allowCallerDispatchGate) beginRemoveCaller() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shuttingDown {
		return false
	}
	g.activeRemovals++
	return true
}

func (g *allowCallerDispatchGate) endRemoveCaller() {
	g.mu.Lock()
	if g.activeRemovals > 0 {
		g.activeRemovals--
	}
	g.notifyDrainedLocked()
	g.mu.Unlock()
}

// commitShutdown 在一次加锁内完成“无在途 allow-caller 操作”的判断和关闭决定，
// 避免判定成功后再放锁导致 SetAllowCaller 在判定与真正退出之间进入。
func (g *allowCallerDispatchGate) commitShutdown() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shuttingDown {
		return true
	}
	if g.pendingSets > 0 || g.activeRemovals > 0 {
		return false
	}
	g.shuttingDown = true
	return true
}

func (g *allowCallerDispatchGate) stopDispatching() {
	g.mu.Lock()
	g.shuttingDown = true
	g.mu.Unlock()
}

func (g *allowCallerDispatchGate) waitDrained() {
	for {
		g.mu.Lock()
		if g.pendingSets == 0 && g.activeRemovals == 0 {
			g.mu.Unlock()
			return
		}
		if g.drainedCh == nil {
			g.drainedCh = make(chan struct{})
		}
		ch := g.drainedCh
		g.mu.Unlock()
		<-ch
	}
}

func (g *allowCallerDispatchGate) notifyDrainedLocked() {
	if g.pendingSets == 0 && g.activeRemovals == 0 && g.drainedCh != nil {
		close(g.drainedCh)
		g.drainedCh = nil
	}
}
