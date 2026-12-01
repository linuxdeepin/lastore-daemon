// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetPackagesPathList_NonexistentDir(t *testing.T) {
	result := getPackagesPathList(system.SystemUpdate, "/nonexistent/path/12345")
	assert.Nil(t, result)
}

func TestResetUpgradeRunningStatus(t *testing.T) {
	m := &Manager{config: newTestConfig(t)}

	// 更新 job 在 Running 之后被取消，恢复为 ready，避免重启后误报更新失败
	m.config.UpgradeStatus.Status = system.UpgradeRunning
	m.resetUpgradeRunningStatus()
	assert.Equal(t, system.UpgradeReady, m.config.UpgradeStatus.Status)

	// 已经处于 failed 时不能被覆盖
	m.config.UpgradeStatus.Status = system.UpgradeFailed
	m.resetUpgradeRunningStatus()
	assert.Equal(t, system.UpgradeFailed, m.config.UpgradeStatus.Status)
}

func TestGenRepoInfo_NonexistentDir(t *testing.T) {
	result := genRepoInfo(system.SystemUpdate, "/nonexistent/path/12345")
	assert.Nil(t, result)
}

func TestGetPackagesPathList_EmptyDir(t *testing.T) {
	dir := t.TempDir()
	result := getPackagesPathList(system.SystemUpdate, dir)
	assert.Nil(t, result)
}

func TestGenRepoInfo_WithFiles(t *testing.T) {
	// Set up source directory with a repo URL
	srcDir := t.TempDir()
	listFile := filepath.Join(srcDir, "test.list")
	require.NoError(t, os.WriteFile(listFile, []byte("deb http://test.example.com/debian stable main\n"), 0644))

	// Save and restore SystemUpdateSource
	origSource := system.SystemUpdateSource
	system.SystemUpdateSource = srcDir
	defer func() { system.SystemUpdateSource = origSource }()

	// Create Packages dir with matching file
	// URIToPath("http://test.example.com/debian") = "test.example.com/debian"
	// ReplaceAll("/", "_") = "test.example.com_debian"
	listDir := t.TempDir()
	pkgFile := filepath.Join(listDir, "test.example.com_debian_dists_stable_main_binary-amd64_Packages")
	require.NoError(t, os.WriteFile(pkgFile, []byte("Package: testpkg\nVersion: 1.0\n"), 0644))

	result := getPackagesPathList(system.SystemUpdate, listDir)
	assert.Len(t, result, 1)
	assert.Contains(t, result[0], "Packages")

	// Test genRepoInfo with same setup
	repoInfos := genRepoInfo(system.SystemUpdate, listDir)
	assert.Len(t, repoInfos, 1)
	assert.NotEmpty(t, repoInfos[0].HashSha256)
	assert.Equal(t, "test.example.com_debian_dists_stable_main_binary-amd64_Packages", repoInfos[0].Name)
}

func TestRetryDistUpgradeNilJob(t *testing.T) {
	err := (&Manager{}).retryDistUpgrade(nil, false)
	assert.Error(t, err)
}

func TestRetryDistUpgradeNoBackupJob(t *testing.T) {
	jm := newTestJobManager()
	up := NewJob(nil, "dist-1", "test", nil, system.DistUpgradeJobType, LockQueue, nil)
	require.NoError(t, jm.addJob(up))
	m := &Manager{jobManager: jm}
	assert.NoError(t, m.retryDistUpgrade(up, false))
}

func TestRetryDistUpgradeBackupNotFailed(t *testing.T) {
	jm := newTestJobManager()
	backup := NewJob(nil, "backup-1", "backup", nil, system.BackupJobType, LockQueue, nil)
	require.NoError(t, jm.addJob(backup))
	up := NewJob(nil, "dist-1", "test", nil, system.DistUpgradeJobType, LockQueue, nil)
	require.NoError(t, jm.addJob(up))
	m := &Manager{jobManager: jm}
	assert.Error(t, m.retryDistUpgrade(up, false))
}

func TestRetryDistUpgradeBackupFailedRetry(t *testing.T) {
	jm := newTestJobManager()
	backup := NewJob(nil, "backup-1", "backup", nil, system.BackupJobType, LockQueue, nil)
	backup.Status = system.FailedStatus
	require.NoError(t, jm.addJob(backup))
	up := NewJob(nil, "dist-1", "test", nil, system.DistUpgradeJobType, LockQueue, nil)
	require.NoError(t, jm.addJob(up))
	m := &Manager{jobManager: jm}
	assert.NoError(t, m.retryDistUpgrade(up, true))
}

func TestRetryDistUpgradeBackupFailedClean(t *testing.T) {
	jm := newTestJobManager()
	backup := NewJob(nil, "backup-1", "backup", nil, system.BackupJobType, LockQueue, nil)
	backup.Status = system.FailedStatus
	require.NoError(t, jm.addJob(backup))
	up := NewJob(nil, "dist-1", "test", nil, system.DistUpgradeJobType, LockQueue, nil)
	require.NoError(t, jm.addJob(up))
	m := &Manager{jobManager: jm}
	assert.NoError(t, m.retryDistUpgrade(up, false))
}
