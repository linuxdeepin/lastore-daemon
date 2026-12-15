// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
// SPDX-License-Identifier: GPL-3.0-or-later

package apt

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeFakeImmutableCtlWithArgs 生成一个把自身参数写入文件的假 deepin-immutable-ctl。
func writeFakeImmutableCtlWithArgs(t *testing.T, argsFile string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "deepin-immutable-ctl")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(argsFile) + "\nexit 0\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return path
}

func waitForArgsFile(t *testing.T, argsFile string) string {
	t.Helper()
	var content string
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(argsFile)
		if err != nil {
			return false
		}
		content = string(data)
		return content != ""
	}, 2*time.Second, 10*time.Millisecond)
	return content
}

// secureTempDir 返回一个仅当前用户可写的临时目录,满足 EnsureRuntimeDir 的校验。
func secureTempDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

func TestHasImmutableExtraPackageListFlag(t *testing.T) {
	assert.True(t, hasImmutableExtraPackageListFlag([]byte(
		"Flags:\n  --extra-package-list string   Path to the extra package list\n")))
	assert.False(t, hasImmutableExtraPackageListFlag([]byte(
		"Flags:\n  --max-recv-speed uint   Set maximum download speed\n")))
}

func TestImmutableCtlSupportsExtraPackageListProbe(t *testing.T) {
	oldImm := DeepinImmutableCtlPath
	t.Cleanup(func() { DeepinImmutableCtlPath = oldImm })

	DeepinImmutableCtlPath = writeScriptBin(t, "deepin-immutable-ctl",
		"echo '  --extra-package-list string   Path to the extra package list'\n")
	assert.True(t, immutableCtlSupportsExtraPackageList())

	DeepinImmutableCtlPath = writeScriptBin(t, "deepin-immutable-ctl",
		"echo '  --max-recv-speed uint'\n")
	assert.False(t, immutableCtlSupportsExtraPackageList())
}

func TestWriteImmutableExtraPackageList(t *testing.T) {
	oldRuntime := immutableExtraPackageListDir
	immutableExtraPackageListDir = secureTempDir(t)
	t.Cleanup(func() { immutableExtraPackageListDir = oldRuntime })

	path, err := writeImmutableExtraPackageList([]string{"pkg-a", "pkg-b"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(path) })

	assert.Equal(t, immutableExtraPackageListDir, filepath.Dir(path))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "pkg-a\npkg-b\n", string(content))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestAppendImmutableExtraPackageListArgs(t *testing.T) {
	oldSupport := immutableCtlExtraPackageListSupport
	oldRuntime := immutableExtraPackageListDir
	t.Cleanup(func() {
		immutableCtlExtraPackageListSupport = oldSupport
		immutableExtraPackageListDir = oldRuntime
	})
	immutableExtraPackageListDir = secureTempDir(t)

	t.Run("job extra packages are written to a list file", func(t *testing.T) {
		immutableCtlExtraPackageListSupport = func() bool { return true }
		got, path := appendImmutableExtraPackageListArgs(
			[]string{"--max-recv-speed", "100"}, []string{"pkg-a", "pkg-b"})
		require.NotEmpty(t, path)
		t.Cleanup(func() { _ = os.Remove(path) })
		assert.Equal(t, []string{"--max-recv-speed", "100", immutableExtraPackageListFlag, path}, got)
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "pkg-a\npkg-b\n", string(content))
	})

	t.Run("job without extra packages keeps the command and skips the probe", func(t *testing.T) {
		immutableCtlExtraPackageListSupport = func() bool {
			t.Fatal("capability probe must not run for a job without extra packages")
			return false
		}
		got, path := appendImmutableExtraPackageListArgs([]string{"--max-recv-speed", "100"}, nil)
		assert.Equal(t, []string{"--max-recv-speed", "100"}, got)
		assert.Empty(t, path)
	})

	t.Run("unsupported tool keeps the command unchanged", func(t *testing.T) {
		immutableCtlExtraPackageListSupport = func() bool { return false }
		got, path := appendImmutableExtraPackageListArgs(
			[]string{"--max-recv-speed", "100"}, []string{"pkg-a"})
		assert.Equal(t, []string{"--max-recv-speed", "100"}, got)
		assert.Empty(t, path)
	})
}

func newIncrementalTestSystem(t *testing.T, argsFile string) *APTSystem {
	t.Helper()
	oldImm := DeepinImmutableCtlPath
	DeepinImmutableCtlPath = writeFakeImmutableCtlWithArgs(t, argsFile)
	t.Cleanup(func() { DeepinImmutableCtlPath = oldImm })
	p := newNoopAPTSystem(t)
	p.IncrementalUpdate = true
	return p
}

func TestAPTSystemIncrementalWithExtraPackageList(t *testing.T) {
	oldSupport := immutableCtlExtraPackageListSupport
	oldRuntime := immutableExtraPackageListDir
	t.Cleanup(func() {
		immutableCtlExtraPackageListSupport = oldSupport
		immutableExtraPackageListDir = oldRuntime
	})
	immutableCtlExtraPackageListSupport = func() bool { return true }
	immutableExtraPackageListDir = secureTempDir(t)

	downloadArgs := filepath.Join(t.TempDir(), "download.args")
	p := newIncrementalTestSystem(t, downloadArgs)
	require.NoError(t, p.DownloadSource("job-download", []string{"pkg1"}, map[string]string{}, map[string]string{
		aptHttpLimitKey: "100",
	}, []string{"pkg-a", "pkg-b"}))
	args := waitForArgsFile(t, downloadArgs)
	assert.Contains(t, args, "--extra-package-list")

	upgradeArgs := filepath.Join(t.TempDir(), "upgrade.args")
	p2 := newIncrementalTestSystem(t, upgradeArgs)
	require.NoError(t, p2.DistUpgrade("job-upgrade", []string{"pkg1"}, map[string]string{}, map[string]string{
		aptHttpLimitKey: "200",
	}, []string{"pkg-a", "pkg-b"}))
	args = waitForArgsFile(t, upgradeArgs)
	assert.Contains(t, args, "--extra-package-list")
}

// 额外包快照是否挂到 job 上由创建 job 时决定;没有快照的 job 不能透传列表文件。
func TestAPTSystemIncrementalWithoutExtraPackages(t *testing.T) {
	oldSupport := immutableCtlExtraPackageListSupport
	oldRuntime := immutableExtraPackageListDir
	t.Cleanup(func() {
		immutableCtlExtraPackageListSupport = oldSupport
		immutableExtraPackageListDir = oldRuntime
	})
	immutableCtlExtraPackageListSupport = func() bool { return true }
	immutableExtraPackageListDir = secureTempDir(t)

	downloadArgs := filepath.Join(t.TempDir(), "download.args")
	p := newIncrementalTestSystem(t, downloadArgs)
	require.NoError(t, p.DownloadSource("job-download", []string{"pkg1"}, map[string]string{}, map[string]string{}, nil))
	args := waitForArgsFile(t, downloadArgs)
	assert.NotContains(t, args, "--extra-package-list")

	upgradeArgs := filepath.Join(t.TempDir(), "upgrade.args")
	p2 := newIncrementalTestSystem(t, upgradeArgs)
	require.NoError(t, p2.DistUpgrade("job-upgrade", []string{"pkg1"}, map[string]string{}, map[string]string{}, nil))
	args = waitForArgsFile(t, upgradeArgs)
	assert.NotContains(t, args, "--extra-package-list")
}

func TestAPTSystemIncrementalWithoutExtraPackageListSupport(t *testing.T) {
	oldSupport := immutableCtlExtraPackageListSupport
	oldRuntime := immutableExtraPackageListDir
	t.Cleanup(func() {
		immutableCtlExtraPackageListSupport = oldSupport
		immutableExtraPackageListDir = oldRuntime
	})

	// 模拟尚未支持该参数的老版本:即使 job 带额外包,命令也必须保持原样
	immutableCtlExtraPackageListSupport = func() bool { return false }
	immutableExtraPackageListDir = secureTempDir(t)
	argsFile := filepath.Join(t.TempDir(), "download.args")
	p := newIncrementalTestSystem(t, argsFile)
	require.NoError(t, p.DownloadSource("job-download", []string{"pkg1"}, map[string]string{}, map[string]string{},
		[]string{"pkg-a"}))
	args := waitForArgsFile(t, argsFile)
	assert.NotContains(t, args, "--extra-package-list")
}
