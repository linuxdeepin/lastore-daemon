// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// installFakeLlCli writes a fake ll-cli script to a temp dir and points
// llCliPath at it so tests never execute the real binary.
func installFakeLlCli(t *testing.T, script string) {
	t.Helper()
	orig := llCliPath
	path := filepath.Join(t.TempDir(), "ll-cli")
	require.NoError(t, os.WriteFile(path, []byte(script), 0755))
	llCliPath = path
	t.Cleanup(func() { llCliPath = orig })
}

// newLinglongTestManager builds a Manager with an indicator that records
// messages, and a config-backed updatePlatform safe to call PostStatusMessage
// on.
func newLinglongTestManager(t *testing.T) (*Manager, *[]string) {
	t.Helper()
	var logs []string
	indicatorMgr := newImmutableManager(func(info system.JobProgressInfo) {
		if info.OnlyLog && len(info.OriginalLog) > 0 {
			logs = append(logs, info.OriginalLog)
		}
	})
	m := newFullManager(t)
	m.immutableManager = indicatorMgr
	return m, &logs
}

func TestLinglongUpgradeDepsCliNotFound(t *testing.T) {
	orig := llCliPath
	llCliPath = filepath.Join(t.TempDir(), "does-not-exist")
	t.Cleanup(func() { llCliPath = orig })

	m, _ := newLinglongTestManager(t)
	err := m.linglongUpgradeDeps("job-1")
	assert.Nil(t, err)
}

func TestLinglongUpgradeDepsSuccess(t *testing.T) {
	installFakeLlCli(t, "#!/bin/sh\necho 'upgrade ok'\nexit 0\n")
	m, logs := newLinglongTestManager(t)

	err := m.linglongUpgradeDeps("job-1")
	assert.Nil(t, err)
	assert.NotEmpty(t, *logs)
	assert.True(t, containsLog(*logs, "completed successfully"))
}

func TestLinglongUpgradeDepsFailure(t *testing.T) {
	installFakeLlCli(t, "#!/bin/sh\necho 'no network' >&2\nexit 1\n")
	m, logs := newLinglongTestManager(t)

	err := m.linglongUpgradeDeps("job-1")
	assert.Nil(t, err)
	assert.NotEmpty(t, *logs)
	assert.True(t, containsLog(*logs, "failed"))
}

func TestLinglongUpgradeDepsTimeout(t *testing.T) {
	installFakeLlCli(t, "#!/bin/sh\nsleep 30\n")
	origTimeout := linglongUpgradeTimeout
	linglongUpgradeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { linglongUpgradeTimeout = origTimeout })

	m, logs := newLinglongTestManager(t)

	err := m.linglongUpgradeDeps("job-1")
	assert.Nil(t, err)
	assert.NotEmpty(t, *logs)
	assert.True(t, containsLog(*logs, "timed out"))
}

func TestLinglongUpgradeDepsNilImmutableManager(t *testing.T) {
	installFakeLlCli(t, "#!/bin/sh\nexit 0\n")
	m := newFullManager(t)

	err := m.linglongUpgradeDeps("job-1")
	assert.Nil(t, err)
}

// containsLog checks whether any entry in logs contains substr.
func containsLog(logs []string, substr string) bool {
	for _, l := range logs {
		if strings.Contains(l, substr) {
			return true
		}
	}
	return false
}
