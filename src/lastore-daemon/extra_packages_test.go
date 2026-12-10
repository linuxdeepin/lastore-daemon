// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseUtcsPackageList(t *testing.T) {
	out := strings.Join([]string{
		"pkg-a",
		"  pkg-b  ",
		"",
		"# 注释",
		"Bad Name",
		"pkg-a",
		"pkg+c",
		"pkg.d",
	}, "\n")

	assert.Equal(t, []string{"pkg-a", "pkg-b", "pkg+c", "pkg.d"}, parseUtcsPackageList(out))
}

func TestCollectUtcsExtraPackages(t *testing.T) {
	useFakeUtcs := func(t *testing.T, body string) {
		t.Helper()
		oldBin := utcsBin
		t.Cleanup(func() { utcsBin = oldBin })
		utcsBin = writeTestScript(t, t.TempDir(), "utcs", body)
	}

	t.Run("missing utcs is an optional source", func(t *testing.T) {
		oldBin := utcsBin
		t.Cleanup(func() { utcsBin = oldBin })
		utcsBin = filepath.Join(t.TempDir(), "utcs-not-installed")

		pkgs, err := collectUtcsExtraPackages(context.Background())
		require.NoError(t, err)
		assert.Empty(t, pkgs)
	})

	t.Run("package list is parsed from a single --list-packages argument", func(t *testing.T) {
		useFakeUtcs(t, `case "$1" in
--help)
	[ "$#" -eq 1 ] || exit 3
	echo "utcs [-opt] [value]..."
	echo "    --list-packages	print the deb packages required by the current hardware"
	;;
--list-packages)
	[ "$#" -eq 1 ] || exit 3
	echo pkg-a
	echo '  pkg-b  '
	echo 'Bad Name'
	echo '# not a package'
	;;
*)
	exit 2
	;;
esac`)

		pkgs, err := collectUtcsExtraPackages(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []string{"pkg-a", "pkg-b"}, pkgs)
	})

	t.Run("old utcs without the flag is never invoked in list mode", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "list-invoked")
		// 老版本 utcs 的 help 里没有 --list-packages;被误调时会留下 marker
		useFakeUtcs(t, fmt.Sprintf(`case "$1" in
--help)
	echo "utcs [-opt] [value]..."
	echo "-h, --help	print this message"
	;;
--list-packages)
	: > %q
	echo pkg-should-not-appear
	;;
*)
	exit 2
	;;
esac`, marker))

		pkgs, err := collectUtcsExtraPackages(context.Background())
		require.NoError(t, err)
		assert.Empty(t, pkgs)
		assert.NoFileExists(t, marker, "list mode must not run on an utcs without the flag")
	})

	t.Run("failed help probe disables the source", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "list-invoked")
		useFakeUtcs(t, fmt.Sprintf(`case "$1" in
--help)
	echo 'E: help is broken' >&2
	exit 1
	;;
--list-packages)
	: > %q
	echo pkg-should-not-appear
	;;
*)
	exit 2
	;;
esac`, marker))

		pkgs, err := collectUtcsExtraPackages(context.Background())
		require.NoError(t, err)
		assert.Empty(t, pkgs)
		assert.NoFileExists(t, marker, "list mode must not run when the probe fails")
	})

	t.Run("command failure is reported", func(t *testing.T) {
		useFakeUtcs(t, `case "$1" in
--help)
	echo "    --list-packages	print the deb packages required by the current hardware"
	;;
--list-packages)
	echo 'E: unexpected failure' >&2
	exit 1
	;;
*)
	exit 2
	;;
esac`)

		pkgs, err := collectUtcsExtraPackages(context.Background())
		assert.Error(t, err)
		assert.Nil(t, pkgs)
		assert.Contains(t, err.Error(), "utcs --list-packages failed")
	})

	t.Run("an implausible package count is rejected", func(t *testing.T) {
		var body strings.Builder
		body.WriteString("case \"$1\" in\n--help)\n\techo '    --list-packages'\n\t;;\n--list-packages)\n")
		for i := 1; i <= utcsMaxPackages+1; i++ {
			fmt.Fprintf(&body, "echo pkg-%d\n", i)
		}
		body.WriteString("\t;;\n*)\n\texit 2\n\t;;\nesac\n")
		useFakeUtcs(t, body.String())

		pkgs, err := collectUtcsExtraPackages(context.Background())
		assert.Error(t, err)
		assert.Nil(t, pkgs)
		assert.Contains(t, err.Error(), "more than the supported")
	})
}

func TestCollectExtraPackages(t *testing.T) {
	saveTestGlobals(t)

	baselineFailed := errors.New("download baseline failed")
	utcsFailed := errors.New("run utcs failed")

	tests := []struct {
		name         string
		baselinePkgs []string
		baselineErr  error
		utcsPkgs     []string
		utcsErr      error
		want         []string
		wantErr      bool
	}{
		{
			name:         "both sources are merged and deduplicated",
			baselinePkgs: []string{"pkg-a", "pkg-b"},
			utcsPkgs:     []string{"pkg-b", "pkg-c"},
			want:         []string{"pkg-a", "pkg-b", "pkg-c"},
		},
		{
			name:        "baseline failure keeps the utcs packages",
			baselineErr: baselineFailed,
			utcsPkgs:    []string{"pkg-c"},
			want:        []string{"pkg-c"},
		},
		{
			name:         "utcs failure keeps the baseline packages",
			baselinePkgs: []string{"pkg-a"},
			utcsErr:      utcsFailed,
			want:         []string{"pkg-a"},
		},
		{
			name:        "all sources failed is an error",
			baselineErr: baselineFailed,
			utcsErr:     utcsFailed,
			wantErr:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collectBaselineExtraPackagesFn = func(context.Context) ([]string, error) {
				return tt.baselinePkgs, tt.baselineErr
			}
			collectUtcsExtraPackagesFn = func(context.Context) ([]string, error) {
				return tt.utcsPkgs, tt.utcsErr
			}

			pkgs, err := collectExtraPackages(context.Background())
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, pkgs)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, pkgs)
		})
	}

	t.Run("canceled context is rejected before any source runs", func(t *testing.T) {
		baselineCalled, utcsCalled := false, false
		collectBaselineExtraPackagesFn = func(context.Context) ([]string, error) {
			baselineCalled = true
			return []string{"pkg-a"}, nil
		}
		collectUtcsExtraPackagesFn = func(context.Context) ([]string, error) {
			utcsCalled = true
			return nil, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		pkgs, err := collectExtraPackages(ctx)
		assert.Error(t, err)
		assert.Nil(t, pkgs)
		assert.False(t, baselineCalled)
		assert.False(t, utcsCalled)
	})

	t.Run("budget exhausted after the first source is an error instead of a partial list", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		collectBaselineExtraPackagesFn = func(context.Context) ([]string, error) {
			// 模拟第一个来源采集成功,但总预算恰好耗尽
			cancel()
			return []string{"pkg-a"}, nil
		}
		utcsCalled := false
		collectUtcsExtraPackagesFn = func(context.Context) ([]string, error) {
			utcsCalled = true
			return []string{"pkg-b"}, nil
		}

		pkgs, err := collectExtraPackages(ctx)
		assert.Error(t, err)
		assert.Nil(t, pkgs)
		// 预算耗尽后不再启动第二个来源
		assert.False(t, utcsCalled)
	})

	t.Run("budget exhausted during the second source is an error instead of a partial list", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		baselineCalled, utcsCalled := false, false
		collectBaselineExtraPackagesFn = func(context.Context) ([]string, error) {
			baselineCalled = true
			return []string{"pkg-a"}, nil
		}
		collectUtcsExtraPackagesFn = func(context.Context) ([]string, error) {
			utcsCalled = true
			// 模拟第二个来源采集到一半时总预算耗尽
			cancel()
			return nil, context.Canceled
		}

		pkgs, err := collectExtraPackages(ctx)
		assert.Error(t, err)
		assert.Nil(t, pkgs)
		// 不能只把基线包的结果交回去
		assert.True(t, baselineCalled)
		assert.True(t, utcsCalled)
	})
}

func TestRefreshExtraPackagesMergesSources(t *testing.T) {
	saveTestGlobals(t)
	baselinePkgsCachePath = filepath.Join(t.TempDir(), "baseline_packages.json")
	system.SystemUpdateSource = t.TempDir()
	baselinePkgInstalled = func(string) bool { return false }
	baselinePkgAvailable = func(string) bool { return true }
	baselineAptGetBin = writeFakeAptGet(t, 0)
	collectBaselineExtraPackagesFn = func(context.Context) ([]string, error) {
		return []string{"pkg-a"}, nil
	}
	collectUtcsExtraPackagesFn = func(context.Context) ([]string, error) {
		return []string{"pkg-b", "pkg-a"}, nil
	}

	m := &Manager{coreList: []string{"core-a"}}
	m.refreshExtraPackages()

	// 合并后的列表继续走原有的过滤、安装模拟、缓存与行式列表落盘
	assert.Equal(t, []string{"pkg-a", "pkg-b"}, m.getExtraPackages())
	assert.Equal(t, []string{"pkg-a", "pkg-b"}, loadExtraPackages())
	content, err := os.ReadFile(baselineExtraPackagesListPath)
	require.NoError(t, err)
	assert.Equal(t, "pkg-a\npkg-b\n", string(content))
}

func TestRefreshExtraPackagesFiltersInstalledUtcsPackage(t *testing.T) {
	saveTestGlobals(t)
	baselinePkgsCachePath = filepath.Join(t.TempDir(), "baseline_packages.json")
	system.SystemUpdateSource = t.TempDir()
	baselinePkgInstalled = func(pkg string) bool { return pkg == "pkg-b" }
	baselinePkgAvailable = func(string) bool { return true }
	baselineAptGetBin = writeFakeAptGet(t, 0)
	collectBaselineExtraPackagesFn = func(context.Context) ([]string, error) {
		return nil, nil
	}
	collectUtcsExtraPackagesFn = func(context.Context) ([]string, error) {
		return []string{"pkg-b"}, nil
	}

	m := &Manager{coreList: []string{"core-a"}}
	m.refreshExtraPackages()

	// utcs 给出的包与基线包使用同一套过滤规则:已安装的不再进入更新流程
	assert.Empty(t, m.getExtraPackages())
	assert.Empty(t, loadExtraPackages())
}
