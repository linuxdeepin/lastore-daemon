package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/stretchr/testify/require"
)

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
			guard := newUpgradePackageGuard("test")
			guard.skipMarker = func() bool { return false }
			var phases []string
			guard.policy = func(phase string) (guardPolicy, error) {
				phases = append(phases, phase)
				if phase == "before" {
					return guardPolicy{tc.before, tc.packages}, nil
				}
				return guardPolicy{tc.after, []string{"new-policy-package"}}, nil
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
			require.Equal(t, []string{"before", "after"}, phases)
			require.Equal(t, tc.queries, queries)
		})
	}
}

func TestUpgradePackageGuardComparison(t *testing.T) {
	const before = "core-one\tamd64\tinstalled\ncore-one\ti386\tinstalled\ncore-two\tall\tinstalled\n"
	const unchanged = before + "core-absent\ti386\tinstalled\n"
	for _, tc := range []struct {
		name, after   string
		lost, warning bool
	}{
		{"same-instances-and-new-install", unchanged, false, false},
		{"foreign-arch-lost", "core-one\tamd64\tinstalled\ncore-two\tall\tinstalled\n", true, false},
		{"residual-config", "core-one\tamd64\tinstalled\ncore-one\ti386\tinstalled\ncore-two\tall\tconfig-files\n", true, false},
		{"one-uncertain-one-lost", "core-one\tamd64\thalf-configured\ncore-one\ti386\tinstalled\ncore-two\t\tnot-installed\n", true, true},
		{"missing-arch-with-other-arch-lost", "core-one\tamd64\tinstalled\ncore-two\t\tinstalled\n", true, true},
		{"only-uncertain", "core-one\tamd64\thalf-configured\ncore-one\ti386\tinstalled\ncore-two\t\tinstalled\n", false, true},
		{"duplicate-instance", unchanged + "core-two\tall\tnot-installed\n", false, true},
		{"unattributed-row-and-loss", "core-one\ti386\tinstalled\n\tall\tnot-installed\n", false, false},
		{"truncated-query", "core-one\ti386\tinstalled\ncore-two\tall\ti", false, false},
		{"empty-query", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := newUpgradePackageGuard("test")
			guard.skipMarker = func() bool { return false }
			on := true
			guard.policy = func(string) (guardPolicy, error) {
				return guardPolicy{&on, []string{"core-one", "core-two", "core-absent"}}, nil
			}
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
			if tc.lost {
				var jobErr *system.JobError
				require.ErrorAs(t, err, &jobErr)
				require.Equal(t, system.ErrorProtectedPackagesLost, jobErr.ErrType)
				require.NotContains(t, jobErr.ErrDetail, "core-")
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
			guard := newUpgradePackageGuard("test")
			on := true
			guard.policy = func(string) (guardPolicy, error) { return guardPolicy{&on, []string{"core-one"}}, nil }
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

func TestUpgradePackageGuardMarkerSkipsOnlyComparison(t *testing.T) {
	guard := newUpgradePackageGuard("test")
	on := true
	guard.policy = func(string) (guardPolicy, error) { return guardPolicy{&on, []string{"core-one"}}, nil }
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
