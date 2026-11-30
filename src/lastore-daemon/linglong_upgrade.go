// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/linuxdeepin/lastore-daemon/src/internal/updateplatform"
)

// llCliPath is the path to the linglong CLI binary. It is a package-level
// variable so that tests can inject a fake script instead of relying on a
// real ll-cli installation.
var llCliPath = "/usr/bin/ll-cli"

// linglongUpgradeTimeout is the maximum duration allowed for
// `ll-cli upgrade --deps-only`. It is a package-level variable so tests can
// shorten it instead of waiting the full 10 minutes.
var linglongUpgradeTimeout = 10 * time.Minute

// linglongUpgradeDeps runs `ll-cli upgrade --deps-only` to update linglong
// runtime dependencies as part of the system upgrade flow. The function
// performs environment detection, progress reporting and logging, and always
// returns nil — linglong dependency upgrade failures must never block the
// main system upgrade process.
func (m *Manager) linglongUpgradeDeps(jobId string) error {
	// Environment detection: skip silently if ll-cli is not installed.
	if !system.NormalFileExists(llCliPath) {
		logger.Infof("ll-cli not found at %s, skipping linglong deps upgrade", llCliPath)
		return nil
	}

	m.linglongLog(jobId, "starting linglong dependency upgrade")
	go func() {
		m.updatePlatform.PostStatusMessage(updateplatform.StatusMessage{
			Type:   "info",
			Detail: "linglong dependency upgrade: starting",
		}, false)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), linglongUpgradeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, llCliPath, "upgrade", "--deps-only")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	output, err := cmd.CombinedOutput()

	if ctx.Err() == context.DeadlineExceeded {
		logger.Warningf("linglong deps upgrade timed out after %v", linglongUpgradeTimeout)
		m.linglongLog(jobId, fmt.Sprintf("linglong dependency upgrade timed out after %v", linglongUpgradeTimeout))
		go func() {
			m.updatePlatform.PostStatusMessage(updateplatform.StatusMessage{
				Type:   "warning",
				Detail: "linglong dependency upgrade: timed out",
			}, false)
		}()
		return nil
	}

	if err != nil {
		logger.Warningf("linglong deps upgrade failed: %v, output: %s", err, string(output))
		m.linglongLog(jobId, fmt.Sprintf("linglong dependency upgrade failed: %v", err))
		go func() {
			m.updatePlatform.PostStatusMessage(updateplatform.StatusMessage{
				Type:   "warning",
				Detail: fmt.Sprintf("linglong dependency upgrade: failed (%v)", err),
			}, false)
		}()
		return nil
	}

	logger.Infof("linglong deps upgrade completed successfully, output: %s", string(output))
	m.linglongLog(jobId, "linglong dependency upgrade completed successfully")
	go func() {
		m.updatePlatform.PostStatusMessage(updateplatform.StatusMessage{
			Type:   "info",
			Detail: "linglong dependency upgrade: completed",
		}, false)
	}()
	return nil
}

// linglongLog writes a log message through both the package logger and the
// immutable manager's indicator (which feeds the job detail log), so the
// message is visible in both the system log and the upgrade job log.
func (m *Manager) linglongLog(jobId, msg string) {
	logger.Info(msg)
	if m.immutableManager != nil {
		m.immutableManager.indicator(system.JobProgressInfo{
			JobId:       jobId,
			OnlyLog:     true,
			OriginalLog: msg,
		})
	}
}
