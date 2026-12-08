package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/stretchr/testify/require"
)

func TestUpgradePackageGuardLoadsLists(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0600))
	}
	encode := func(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }
	encoded := encode(" # comment\ncore-b\ninvalid:name\ncore-a\n")
	write("default.list", encoded[:4]+" \t\r\n\v\f"+encoded[4:])
	write("extra.list", encode("core-c\ncore-a\n"))
	write("broken.list", encode("core-bad")+"!")
	write("bad-utf8.list", encode("core-invalid\n\xff"))
	write("ignored.txt", encode("core-ignored"))
	require.NoError(t, os.Symlink("ignored.txt", filepath.Join(dir, "linked.list")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "nested.list"), 0700))
	write("nested.list/extra.list", encode("core-nested"))
	var warnings []string
	warn := func(message string) { warnings = append(warnings, message) }
	require.Equal(t, []string{"core-a", "core-b", "core-c"}, loadGuardPackageLists(dir, warn))
	require.Len(t, warnings, 3)
	require.NoError(t, os.Symlink(dir, filepath.Join(dir, "linked-dir")))
	require.Empty(t, loadGuardPackageLists(filepath.Join(dir, "linked-dir"), warn))
	require.Len(t, warnings, 4)
}

func TestUpgradePackageGuardSwitchesAndBaseline(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name          string
		before, after *bool
		packages      []string
		queries       int
	}{
		{"on-on", &on, &on, []string{"core-one"}, 2},
		{"on-off", &on, &off, []string{"core-one"}, 1},
		{"off-on", &off, &on, nil, 0},
		{"off-off", &off, &off, nil, 0},
		{"before-error", nil, &on, nil, 0},
		{"after-error", &on, nil, []string{"core-one"}, 1},
		{"empty-policy", &on, &on, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := newUpgradePackageGuard("test", nil)
			guard.skipMarker = func() bool { return false }
			var reads int
			guard.readEnabled = func() (bool, error) {
				result := tc.after
				if reads == 0 {
					result = tc.before
				}
				reads++
				if result == nil {
					return false, errors.New("DConfig unavailable")
				}
				return *result, nil
			}
			var loads int
			guard.loadPackages = func() []string {
				loads++
				return tc.packages
			}
			queries := 0
			guard.snapshot = func(names []string) (*guardSnapshot, error) {
				queries++
				require.Equal(t, tc.packages, names)
				return parseGuardSnapshot("core-one\tamd64\tinstalled\n", names, func(string) {})
			}
			guard.captureBaseline()
			guard.captureBaseline()
			require.NoError(t, guard.verify())
			require.Equal(t, 2, reads)
			if tc.before != nil && *tc.before {
				require.Equal(t, 1, loads)
			} else {
				require.Zero(t, loads)
			}
			require.Equal(t, tc.queries, queries)
		})
	}
}

func TestUpgradePackageGuardComparison(t *testing.T) {
	const before = "core-one\tamd64\tinstalled\ncore-one\ti386\tinstalled\ncore-two\tall\tinstalled\n"
	const unchanged = before + "core-absent\ti386\tinstalled\n"
	for _, tc := range []struct {
		name, after, lost string
		warning           bool
	}{
		{"same-instances-and-new-install", unchanged, "", false},
		{"foreign-arch-lost", "core-one\tamd64\tinstalled\ncore-two\tall\tinstalled\n", "core-one:i386", false},
		{"residual-config", "core-one\tamd64\tinstalled\ncore-one\ti386\tinstalled\ncore-two\tall\tconfig-files\n", "core-two:all", false},
		{"one-uncertain-one-lost", "core-one\tamd64\thalf-configured\ncore-one\ti386\tinstalled\ncore-two\t\tnot-installed\n", "core-two:all", true},
		{"missing-arch-with-other-arch-lost", "core-one\tamd64\tinstalled\ncore-two\t\tinstalled\n", "core-one:i386", true},
		{"only-uncertain", "core-one\tamd64\thalf-configured\ncore-one\ti386\tinstalled\ncore-two\t\tinstalled\n", "", true},
		{"duplicate-instance", unchanged + "core-two\tall\tnot-installed\n", "", true},
		{"unattributed-row-and-absent-instance", "\tamd64\tinstalled\ncore-one\ti386\tinstalled\ncore-two\tall\tinstalled\n", "core-one:amd64", true},
		{"unattributed-row-and-confirmed-loss", "invalid:name\tamd64\tinstalled\ncore-one\ti386\tinstalled\ncore-two\tall\tconfig-files\n", "core-one:amd64, core-two:all", true},
		{"unattributed-row-without-loss", "\tamd64\tinstalled\n" + unchanged, "", true},
		{"truncated-query", "core-one\ti386\tinstalled\ncore-two\tall\ti", "", false},
		{"empty-query", "", "", false},
		{"multiple-instances-lost", "core-absent\ti386\tinstalled\n", "core-one:amd64, core-one:i386, core-two:all", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := newUpgradePackageGuard("test", nil)
			guard.skipMarker = func() bool { return false }
			guard.readEnabled = func() (bool, error) { return true, nil }
			guard.loadPackages = func() []string { return []string{"core-one", "core-two", "core-absent"} }
			var warnings []string
			guard.snapshot = func(names []string) (*guardSnapshot, error) {
				output := before
				if guard.baseline != nil {
					output = tc.after
				}
				return parseGuardSnapshot(output, names, func(warning string) { warnings = append(warnings, warning) })
			}
			guard.captureBaseline()
			err := guard.verify()
			if tc.lost != "" {
				var jobErr *system.JobError
				require.ErrorAs(t, err, &jobErr)
				require.Equal(t, system.ErrorProtectedPackagesLost, jobErr.ErrType)
				require.Equal(t, "Protected packages missing after upgrade: "+tc.lost, jobErr.ErrDetail)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.warning, len(warnings) != 0)
		})
	}
}

func TestUpgradePackageGuardSnapshotFailure(t *testing.T) {
	for _, failBefore := range []bool{true, false} {
		t.Run(fmt.Sprintf("fail-before=%t", failBefore), func(t *testing.T) {
			guard := newUpgradePackageGuard("test", nil)
			guard.readEnabled = func() (bool, error) { return true, nil }
			guard.loadPackages = func() []string { return []string{"core-one"} }
			calls := 0
			guard.snapshot = func(names []string) (*guardSnapshot, error) {
				calls++
				if failBefore || calls == 2 {
					return nil, fmt.Errorf("query failed")
				}
				return parseGuardSnapshot("core-one\tamd64\tinstalled\n", names, func(string) {})
			}
			guard.captureBaseline()
			require.NoError(t, guard.verify())
			if failBefore {
				require.Equal(t, 1, calls)
			} else {
				require.Equal(t, 2, calls)
			}
		})
	}
}

func TestUpgradePackageGuardSkipMarker(t *testing.T) {
	directory := t.TempDir()
	marker := filepath.Join(directory, "skip")
	target := filepath.Join(directory, "regular")
	require.NoError(t, os.WriteFile(target, nil, 0600))
	require.NoError(t, os.Symlink(target, marker))
	require.False(t, guardSkipMarkerPresent(marker))
	require.NoError(t, os.Remove(marker))
	require.NoError(t, os.Rename(target, marker))
	require.Equal(t, os.Geteuid() == 0, guardSkipMarkerPresent(marker))
	require.NoError(t, os.Chmod(marker, 0666))
	require.False(t, guardSkipMarkerPresent(marker))
}

type rootOwnedMarkerInfo struct {
	os.FileInfo
}

func (rootOwnedMarkerInfo) Sys() any {
	return &syscall.Stat_t{Uid: 0}
}

func TestUpgradePackageGuardAcceptsRootOwnedSkipMarker(t *testing.T) {
	directory := t.TempDir()
	require.NoError(t, os.Chmod(directory, 0700))
	marker := filepath.Join(directory, "skip")
	require.NoError(t, os.WriteFile(marker, nil, 0600))
	lstat := func(path string) (os.FileInfo, error) {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		return rootOwnedMarkerInfo{info}, nil
	}
	require.True(t, checkGuardSkipMarker(marker, lstat))
	require.NoError(t, os.Chmod(marker, 0666))
	require.False(t, checkGuardSkipMarker(marker, lstat))
}

func TestUpgradePackageGuardMarkerSkipsOnlyComparison(t *testing.T) {
	guard := newUpgradePackageGuard("test", nil)
	guard.readEnabled = func() (bool, error) { return true, nil }
	guard.loadPackages = func() []string { return []string{"core-one"} }
	queries := 0
	guard.snapshot = func(names []string) (*guardSnapshot, error) {
		queries++
		output := "core-one\tamd64\tinstalled\n"
		if queries == 2 {
			output = "other-package\tamd64\tinstalled\n"
		}
		return parseGuardSnapshot(output, names, func(string) {})
	}
	guard.skipMarker = func() bool {
		require.Equal(t, 2, queries)
		return true
	}
	guard.captureBaseline()
	require.NoError(t, guard.verify())
}
