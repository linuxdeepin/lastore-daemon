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

func writeExtraPackageListFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "baseline_packages.list")
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))
	return path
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

func TestAppendImmutableExtraPackageListArgs(t *testing.T) {
	oldSupport := immutableCtlExtraPackageListSupport
	oldPath := immutableExtraPackageListPath
	t.Cleanup(func() {
		immutableCtlExtraPackageListSupport = oldSupport
		immutableExtraPackageListPath = oldPath
	})

	tests := []struct {
		name      string
		file      string
		exists    bool
		supported bool
		wantFlag  bool
	}{
		{
			name:      "supported and non-empty list",
			file:      "pkg-a\n",
			exists:    true,
			supported: true,
			wantFlag:  true,
		},
		{
			name:      "unsupported tool keeps the command unchanged",
			file:      "pkg-a\n",
			exists:    true,
			supported: false,
		},
		{
			name:      "empty list is not passed",
			file:      "",
			exists:    true,
			supported: true,
		},
		{
			name:      "missing list is not passed",
			exists:    false,
			supported: true,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			immutableCtlExtraPackageListSupport = func() bool { return tt.supported }
			if tt.exists {
				immutableExtraPackageListPath = writeExtraPackageListFile(t, tt.file)
			} else {
				immutableExtraPackageListPath = filepath.Join(t.TempDir(), "missing.list")
			}
			got := appendImmutableExtraPackageListArgs([]string{"--max-recv-speed", "100"})
			want := []string{"--max-recv-speed", "100"}
			if tt.wantFlag {
				want = append(want, "--extra-package-list", immutableExtraPackageListPath)
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestAPTSystemIncrementalWithExtraPackageList(t *testing.T) {
	oldSupport := immutableCtlExtraPackageListSupport
	oldImm := DeepinImmutableCtlPath
	oldPath := immutableExtraPackageListPath
	t.Cleanup(func() {
		immutableCtlExtraPackageListSupport = oldSupport
		DeepinImmutableCtlPath = oldImm
		immutableExtraPackageListPath = oldPath
	})

	immutableCtlExtraPackageListSupport = func() bool { return true }
	immutableExtraPackageListPath = writeExtraPackageListFile(t, "pkg-a\npkg-b\n")

	downloadArgs := filepath.Join(t.TempDir(), "download.args")
	DeepinImmutableCtlPath = writeFakeImmutableCtlWithArgs(t, downloadArgs)
	p := newNoopAPTSystem(t)
	p.IncrementalUpdate = true
	require.NoError(t, p.DownloadSource("job-download", []string{"pkg1"}, map[string]string{}, map[string]string{
		aptHttpLimitKey: "100",
	}))
	args := waitForArgsFile(t, downloadArgs)
	assert.Contains(t, args, "--extra-package-list")
	assert.Contains(t, args, immutableExtraPackageListPath)

	upgradeArgs := filepath.Join(t.TempDir(), "upgrade.args")
	DeepinImmutableCtlPath = writeFakeImmutableCtlWithArgs(t, upgradeArgs)
	p2 := newNoopAPTSystem(t)
	p2.IncrementalUpdate = true
	require.NoError(t, p2.DistUpgrade("job-upgrade", []string{"pkg1"}, map[string]string{}, map[string]string{
		aptHttpLimitKey: "200",
	}))
	args = waitForArgsFile(t, upgradeArgs)
	assert.Contains(t, args, "--extra-package-list")
	assert.Contains(t, args, immutableExtraPackageListPath)
}

func TestAPTSystemIncrementalWithoutExtraPackageListSupport(t *testing.T) {
	oldSupport := immutableCtlExtraPackageListSupport
	oldImm := DeepinImmutableCtlPath
	oldPath := immutableExtraPackageListPath
	t.Cleanup(func() {
		immutableCtlExtraPackageListSupport = oldSupport
		DeepinImmutableCtlPath = oldImm
		immutableExtraPackageListPath = oldPath
	})

	// 模拟尚未支持该参数的老版本:列表文件存在,命令也必须保持原样
	immutableCtlExtraPackageListSupport = func() bool { return false }
	immutableExtraPackageListPath = writeExtraPackageListFile(t, "pkg-a\n")
	argsFile := filepath.Join(t.TempDir(), "download.args")
	DeepinImmutableCtlPath = writeFakeImmutableCtlWithArgs(t, argsFile)

	p := newNoopAPTSystem(t)
	p.IncrementalUpdate = true
	require.NoError(t, p.DownloadSource("job-download", []string{"pkg1"}, map[string]string{}, map[string]string{}))
	args := waitForArgsFile(t, argsFile)
	assert.NotContains(t, args, "--extra-package-list")
}
