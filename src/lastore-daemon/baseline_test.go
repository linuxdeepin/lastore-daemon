// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDistUpgradePackagesGatesExtraPackagesByMode(t *testing.T) {
	tests := []struct {
		name string
		mode system.UpdateType
		want []string
	}{
		{
			name: "system update appends baseline extra packages",
			mode: system.SystemUpdate,
			want: []string{"core-a", "core-b", "extra-a", "extra-b"},
		},
		{
			name: "security update keeps the core list only",
			mode: system.SecurityUpdate,
			want: []string{"core-a", "core-b"},
		},
		{
			name: "combined update appends baseline extra packages once",
			mode: system.SystemUpdate | system.SecurityUpdate,
			want: []string{"core-a", "core-b", "extra-a", "extra-b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manager{coreList: []string{"core-a", "core-b"}}
			// core-a 同时出现在额外包里,用于确认去重
			m.setExtraPackages([]string{"extra-a", "extra-b", "core-a"})
			assert.Equal(t, tt.want, m.distUpgradePackages(tt.mode))
		})
	}
}

func TestSystemUpdateQueryPackagesByMode(t *testing.T) {
	m := &Manager{coreList: []string{"core-a"}}
	m.setExtraPackages([]string{"extra-a"})

	// 不含系统更新时保持原有行为:不带任何包,由 apt 统计该仓库的全部升级
	assert.Nil(t, m.systemUpdateQueryPackages(system.SecurityUpdate))
	assert.Equal(t, []string{"core-a", "extra-a"}, m.systemUpdateQueryPackages(system.SystemUpdate))
}

// writeFakeAptGet 生成一个假的 apt-get:把收到的参数写到 $ARGS_FILE,并按 exitCode 退出。
func writeFakeAptGet(t *testing.T, exitCode int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "apt-get")
	script := "#!/bin/sh\n" +
		"if [ -n \"$ARGS_FILE\" ]; then printf '%s\\n' \"$@\" > \"$ARGS_FILE\"; fi\n" +
		"echo 'E: simulated failure' >&2\n" +
		"exit " + strconv.Itoa(exitCode) + "\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return path
}

// writeFakeAptGetPlan 生成一个假的 apt-get:不带额外包时打印 basePlan,带 extra-a 时打印 extraPlan。
func writeFakeAptGetPlan(t *testing.T, basePlan, extraPlan string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "apt-get")
	script := "#!/bin/sh\ncase \" $* \" in\n" +
		"  *\" extra-a \"*)\n" + extraPlan + "\n    ;;\n" +
		"  *)\n" + basePlan + "\n    ;;\nesac\nexit 0\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return path
}

func saveTestGlobals(t *testing.T) {
	t.Helper()
	oldCachePath := baselinePkgsCachePath
	oldListPath := baselineExtraPackagesListPath
	oldAptGetBin := baselineAptGetBin
	oldCollect := collectBaselineExtraPackagesFn
	oldExtraCollect := collectExtraPackagesFn
	oldUtcsBin := utcsBin
	oldUtcsCollect := collectUtcsExtraPackagesFn
	oldInstalled := baselinePkgInstalled
	oldAvailable := baselinePkgAvailable
	oldSource := system.SystemUpdateSource
	baselineExtraPackagesListPath = filepath.Join(t.TempDir(), "baseline_packages.list")
	// 默认不引入 utcs 来源:单元测试不能依赖宿主机是否安装了 utcs
	utcsBin = filepath.Join(t.TempDir(), "utcs-not-installed")
	collectUtcsExtraPackagesFn = func(context.Context) ([]string, error) { return nil, nil }
	t.Cleanup(func() {
		baselinePkgsCachePath = oldCachePath
		baselineExtraPackagesListPath = oldListPath
		baselineAptGetBin = oldAptGetBin
		collectBaselineExtraPackagesFn = oldCollect
		collectExtraPackagesFn = oldExtraCollect
		utcsBin = oldUtcsBin
		collectUtcsExtraPackagesFn = oldUtcsCollect
		baselinePkgInstalled = oldInstalled
		baselinePkgAvailable = oldAvailable
		system.SystemUpdateSource = oldSource
	})
}

func TestCheckExtraPackagesInstallable(t *testing.T) {
	saveTestGlobals(t)
	system.SystemUpdateSource = t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("ARGS_FILE", argsFile)

	t.Run("no extra package skips the simulation", func(t *testing.T) {
		baselineAptGetBin = filepath.Join(t.TempDir(), "does-not-exist")
		assert.True(t, checkExtraPackagesInstallable(context.Background(), []string{"core-a"}, nil))
	})

	t.Run("installable extra packages keep the list", func(t *testing.T) {
		require.NoError(t, os.RemoveAll(argsFile))
		baselineAptGetBin = writeFakeAptGet(t, 0)
		assert.True(t, checkExtraPackagesInstallable(context.Background(), []string{"core-a"}, []string{"extra-a"}))
		content, err := os.ReadFile(argsFile)
		require.NoError(t, err)
		args := strings.Split(strings.TrimSpace(string(content)), "\n")
		assert.Contains(t, args, "dist-upgrade")
		assert.Contains(t, args, "-s")
		assert.Contains(t, args, "core-a")
		assert.Contains(t, args, "extra-a")
		assert.Contains(t, args, "Dir::Etc::SourceParts="+system.GetCategorySourceMap()[system.SystemUpdate])
	})

	t.Run("uninstallable extra packages are rejected", func(t *testing.T) {
		baselineAptGetBin = writeFakeAptGet(t, 100)
		assert.False(t, checkExtraPackagesInstallable(context.Background(), []string{"core-a"}, []string{"extra-a"}))
	})

	t.Run("missing system source fails closed", func(t *testing.T) {
		oldSource := system.SystemUpdateSource
		system.SystemUpdateSource = filepath.Join(t.TempDir(), "missing")
		t.Cleanup(func() { system.SystemUpdateSource = oldSource })
		baselineAptGetBin = writeFakeAptGet(t, 0)
		assert.False(t, checkExtraPackagesInstallable(context.Background(), []string{"core-a"}, []string{"extra-a"}))
	})

	t.Run("extra packages that add removals are rejected", func(t *testing.T) {
		baselineAptGetBin = writeFakeAptGetPlan(t,
			"echo 'The following packages will be REMOVED:'\necho '  pkg-shared'",
			"echo 'The following packages will be REMOVED:'\necho '  pkg-shared'\necho '  pkg-extra'")
		assert.False(t, checkExtraPackagesInstallable(context.Background(), []string{"core-a"}, []string{"extra-a"}))
	})

	t.Run("removals shared with the ordinary plan are accepted", func(t *testing.T) {
		baselineAptGetBin = writeFakeAptGetPlan(t,
			"echo 'The following packages will be REMOVED:'\necho '  pkg-shared'",
			"echo 'The following packages will be REMOVED:'\necho '  pkg-shared'")
		assert.True(t, checkExtraPackagesInstallable(context.Background(), []string{"core-a"}, []string{"extra-a"}))
	})

	t.Run("extra packages that add downgrades are rejected", func(t *testing.T) {
		baselineAptGetBin = writeFakeAptGetPlan(t,
			"true",
			"echo 'The following packages will be DOWNGRADED:'\necho '  pkg-downgraded'")
		assert.False(t, checkExtraPackagesInstallable(context.Background(), []string{"core-a"}, []string{"extra-a"}))
	})

	t.Run("canceled context is rejected", func(t *testing.T) {
		baselineAptGetBin = writeFakeAptGet(t, 0)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		assert.False(t, checkExtraPackagesInstallable(ctx, []string{"core-a"}, []string{"extra-a"}))
	})
}

func TestSaveExtraPackagesEmpty(t *testing.T) {
	saveTestGlobals(t)
	baselinePkgsCachePath = filepath.Join(t.TempDir(), "baseline_packages.json")

	require.NoError(t, saveExtraPackages(nil))
	content, err := os.ReadFile(baselinePkgsCachePath)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(content))
	content, err = os.ReadFile(baselineExtraPackagesListPath)
	require.NoError(t, err)
	assert.Empty(t, string(content))
	assert.Empty(t, loadExtraPackages())
}

func TestExtraPackagesListFile(t *testing.T) {
	saveTestGlobals(t)
	baselinePkgsCachePath = filepath.Join(t.TempDir(), "baseline_packages.json")

	require.NoError(t, saveExtraPackages([]string{"pkg-a", "pkg-b"}))
	content, err := os.ReadFile(baselineExtraPackagesListPath)
	require.NoError(t, err)
	assert.Equal(t, "pkg-a\npkg-b\n", string(content))

	// 列表置空时行式文件同步清空
	m := &Manager{}
	m.clearExtraPackages()
	content, err = os.ReadFile(baselineExtraPackagesListPath)
	require.NoError(t, err)
	assert.Empty(t, string(content))
}

func TestRefreshExtraPackages(t *testing.T) {
	saveTestGlobals(t)
	baselinePkgsCachePath = filepath.Join(t.TempDir(), "baseline_packages.json")
	system.SystemUpdateSource = t.TempDir()
	baselinePkgInstalled = func(string) bool { return false }
	baselinePkgAvailable = func(string) bool { return true }

	collectFailed := func(context.Context) ([]string, error) {
		return nil, errors.New("download baseline failed")
	}
	collectExtra := func(context.Context) ([]string, error) {
		return []string{"extra-a"}, nil
	}

	tests := []struct {
		name    string
		collect func(context.Context) ([]string, error)
		aptExit int
		want    []string
	}{
		{"collection failure clears the cached list", collectFailed, 0, nil},
		{"validated extra packages are kept", collectExtra, 0, []string{"extra-a"}},
		{"uninstallable extra packages are dropped", collectExtra, 100, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 旧缓存必须被本轮结论覆盖,不能被沿用
			require.NoError(t, saveExtraPackages([]string{"stale-extra"}))
			collectBaselineExtraPackagesFn = tt.collect
			baselineAptGetBin = writeFakeAptGet(t, tt.aptExit)

			m := &Manager{coreList: []string{"core-a"}}
			m.refreshExtraPackages()

			assert.Equal(t, tt.want, m.getExtraPackages())
			assert.ElementsMatch(t, tt.want, loadExtraPackages())
		})
	}
}

func TestLoadCachedExtraPackagesTrustsCache(t *testing.T) {
	saveTestGlobals(t)
	baselinePkgsCachePath = filepath.Join(t.TempDir(), "baseline_packages.json")
	require.NoError(t, saveExtraPackages([]string{"pkg-a"}))
	baselinePkgAvailable = func(string) bool { return false }

	m := &Manager{}
	m.loadCachedExtraPackages()

	// 缓存写入前已经校验过,启动时不应再探测(探测失败会把列表误删)
	assert.Equal(t, []string{"pkg-a"}, m.getExtraPackages())
	content, err := os.ReadFile(baselineExtraPackagesListPath)
	require.NoError(t, err)
	assert.Equal(t, "pkg-a\n", string(content))
}

func writeTestScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	return path
}

func TestBaselineLimitedBuffer(t *testing.T) {
	buf := &baselineLimitedBuffer{limit: 4}
	n, err := buf.Write([]byte("abcdef"))
	assert.NoError(t, err)
	// 必须报告写入了全部字节,否则 os/exec 的管道拷贝会以 short write 失败
	assert.Equal(t, 6, n)
	assert.Equal(t, "abcd", buf.String())
	assert.True(t, buf.truncated)

	n, err = buf.Write([]byte("x"))
	assert.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.True(t, buf.truncated)
}

func TestParseBaselineAptPlan(t *testing.T) {
	out := strings.Join([]string{
		"NOTE: This is only a simulation!",
		"The following packages will be REMOVED:",
		"  pkg-a pkg-b",
		"  pkg-c",
		"The following packages will be DOWNGRADED:",
		"  pkg-d (2.0 => 1.0)",
		"The following packages will be upgraded:",
		"  pkg-e",
	}, "\n")

	removed, downgraded := parseBaselineAptPlan(out)
	assert.Equal(t, []string{"pkg-a", "pkg-b", "pkg-c"}, removed)
	assert.Equal(t, []string{"pkg-d"}, downgraded)
}

func TestRunBaselineScriptUsesCleanEnvironment(t *testing.T) {
	script := writeTestScript(t, t.TempDir(), "env.sh",
		`printf '%s|%s|%s|%s\n' "$PATH" "$HOME" "$LC_ALL" "${BASELINE_SECRET:-unset}"`)
	t.Setenv("BASELINE_SECRET", "leak")

	out, err := runBaselineScript(context.Background(), script)
	require.NoError(t, err)

	fields := strings.Split(out, "|")
	require.Len(t, fields, 4)
	assert.Equal(t, "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", fields[0])
	assert.Equal(t, "/", fields[1])
	assert.Equal(t, "C", fields[2])
	// 守护进程的环境变量不能泄漏给仓库脚本
	assert.Equal(t, "unset", fields[3])
}

func TestRunBaselineScriptCapsOutput(t *testing.T) {
	script := writeTestScript(t, t.TempDir(), "flood.sh", "yes x | head -c 200000")

	out, err := runBaselineScript(context.Background(), script)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(out), baselineMaxOutputBytes)
}

func TestRunBaselineScriptTimeoutDoesNotBlockOnChildren(t *testing.T) {
	// 子进程继承 stdout 并继续运行:只杀直接子进程会让 Wait 卡住
	script := writeTestScript(t, t.TempDir(), "hang.sh", "sleep 60 &\nsleep 60")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := runBaselineScript(ctx, script)
	elapsed := time.Since(start)

	assert.Error(t, err)
	assert.Less(t, elapsed, 5*time.Second)
}

func TestListBaselinePackagesBudgetAndLimits(t *testing.T) {
	t.Run("budget exceeded returns an error instead of a partial list", func(t *testing.T) {
		dir := t.TempDir()
		// 先返回一个有效包,再让第二个脚本卡住,确认预算耗尽时不会交回部分列表
		writeTestScript(t, dir, "01-ok.sh", `case "$1" in check) echo yes;; name) echo pkg-a;; esac`)
		writeTestScript(t, dir, "02-slow.sh", "sleep 60")

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		pkgs, err := listBaselinePackages(ctx, dir)
		assert.Error(t, err)
		assert.Nil(t, pkgs)
	})

	t.Run("too many condition scripts is an error", func(t *testing.T) {
		dir := t.TempDir()
		for i := 0; i <= baselineMaxScripts; i++ {
			writeTestScript(t, dir, fmt.Sprintf("s%03d.sh", i), "exit 0")
		}
		_, err := listBaselinePackages(context.Background(), dir)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "more than the supported")
	})

	t.Run("unexpected file names are skipped", func(t *testing.T) {
		dir := t.TempDir()
		writeTestScript(t, dir, "01-ok.sh", `case "$1" in check) echo yes;; name) echo pkg-a;; esac`)
		writeTestScript(t, dir, "bad name.sh", `case "$1" in check) echo yes;; name) echo pkg-b;; esac`)

		pkgs, err := listBaselinePackages(context.Background(), dir)
		require.NoError(t, err)
		assert.Equal(t, []string{"pkg-a"}, pkgs)
	})
}

func TestBaselineConditionPackage(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
		ok   bool
	}{
		{"needed", `case "$1" in check) echo yes;; name) echo pkg-a;; esac`, "pkg-a", true},
		{"not needed", `case "$1" in check) echo no;; name) echo pkg-a;; esac`, "", false},
		{"invalid check output", `case "$1" in check) echo maybe;; name) echo pkg-a;; esac`, "", false},
		{"check command fails", `case "$1" in check) exit 1;; name) echo pkg-a;; esac`, "", false},
		{"invalid package name", `case "$1" in check) echo yes;; name) echo 'Bad Name';; esac`, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := writeTestScript(t, t.TempDir(), "cond.sh", tt.body)
			got, ok := baselineConditionPackage(context.Background(), script)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
