package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
)

const (
	packageGuardSkipPath   = "/run/lastore/skip-package-guard-check"
	packageGuardPythonPath = "/usr/bin/python3"
	packageGuardPolicyPath = "/usr/libexec/lastore-daemon/package-guard-upgrade-policy.py"
)

var (
	guardPackageName  = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)
	guardArchitecture = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

type guardPolicy struct {
	Enabled  *bool    `json:"enabled"`
	Packages []string `json:"packages"`
}

type guardPackageInstance struct {
	name, arch string
}

type guardSnapshot struct {
	states            map[guardPackageInstance]string
	uncertainPackages map[string]bool
}

type upgradePackageGuard struct {
	jobID        string
	baselineOnce sync.Once
	packages     []string
	baseline     *guardSnapshot
	policy       func(string) (guardPolicy, error)
	snapshot     func([]string) (*guardSnapshot, error)
	skipMarker   func() bool
}

func newUpgradePackageGuard(jobID string) *upgradePackageGuard {
	g := &upgradePackageGuard{jobID: jobID}
	g.policy = g.readPolicy
	g.snapshot = g.readSnapshot
	g.skipMarker = func() bool { return guardSkipMarkerPresent(packageGuardSkipPath) }
	return g
}

func (g *upgradePackageGuard) readPolicy(phase string) (guardPolicy, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, packageGuardPythonPath, "-B", packageGuardPolicyPath, phase)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if stderr.Len() != 0 {
		logger.Warningf("package guard job %s %s policy: %s", g.jobID, phase, strings.TrimSpace(stderr.String()))
	}
	var policy guardPolicy
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return policy, err
	}
	if err := json.Unmarshal(output, &policy); err != nil {
		return policy, err
	}
	return policy, nil
}

func (g *upgradePackageGuard) readSnapshot(names []string) (*guardSnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/dpkg-query", "--admindir=/var/lib/dpkg", "-W", "-f=${Package}\t${Architecture}\t${db:Status-Status}\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || stderr.Len() != 0 {
		return nil, fmt.Errorf("dpkg-query result %v, stderr %q", err, strings.TrimSpace(stderr.String()))
	}
	return parseGuardSnapshot(string(output), names, func(msg string) {
		logger.Warningf("package guard job %s: %s", g.jobID, msg)
	})
}

func parseGuardSnapshot(output string, names []string, warn func(string)) (*guardSnapshot, error) {
	if output == "" || output == "\n" {
		return nil, fmt.Errorf("dpkg-query returned an empty package database")
	}
	if !strings.HasSuffix(output, "\n") {
		return nil, fmt.Errorf("dpkg-query returned an incomplete package database")
	}
	protected := make(map[string]bool, len(names))
	for _, name := range names {
		if !guardPackageName.MatchString(name) {
			return nil, fmt.Errorf("invalid protected package name %q", name)
		}
		protected[name] = true
	}
	snapshot := &guardSnapshot{
		states:            make(map[guardPackageInstance]string),
		uncertainPackages: make(map[string]bool),
	}
	for _, line := range strings.Split(strings.TrimSuffix(output, "\n"), "\n") {
		fields := strings.Split(line, "\t")
		name := fields[0]
		if !guardPackageName.MatchString(name) {
			return nil, fmt.Errorf("cannot identify the package in dpkg-query record %q", line)
		}
		if !protected[name] {
			continue
		}
		if len(fields) == 3 && fields[1] == "" && fields[2] == "not-installed" {
			continue // dpkg can register an uninstalled selection without an architecture.
		}
		if len(fields) < 2 || !guardArchitecture.MatchString(fields[1]) {
			snapshot.uncertainPackages[name] = true
			warn(fmt.Sprintf("skipping all architectures of %s: invalid dpkg-query record %q", name, line))
			continue
		}
		instance := guardPackageInstance{name, fields[1]}
		status := "unknown"
		if _, duplicate := snapshot.states[instance]; duplicate {
			warn(fmt.Sprintf("skipping %s:%s: duplicate dpkg-query records", instance.name, instance.arch))
		} else if len(fields) == 3 {
			status = fields[2]
			switch status {
			case "installed", "not-installed", "config-files":
			default:
				warn(fmt.Sprintf("skipping %s:%s: uncertain dpkg state %q", instance.name, instance.arch, status))
			}
		} else {
			warn(fmt.Sprintf("skipping %s:%s: invalid dpkg-query record %q", instance.name, instance.arch, line))
		}
		snapshot.states[instance] = status
	}
	return snapshot, nil
}

func (g *upgradePackageGuard) captureBaseline() {
	g.baselineOnce.Do(func() {
		policy, err := g.policy("before")
		if err != nil || policy.Enabled == nil {
			logger.Warningf("package guard job %s: skipping baseline, initial switch unavailable (%v)", g.jobID, err)
			return
		}
		if !*policy.Enabled || len(policy.Packages) == 0 {
			logger.Infof("package guard job %s: skipping baseline, enabled=%t, protected packages=%v", g.jobID, *policy.Enabled, policy.Packages)
			return
		}
		g.packages = policy.Packages
		g.baseline, err = g.snapshot(g.packages)
		if err != nil {
			logger.Warningf("package guard job %s: skipping baseline for %v: %v", g.jobID, g.packages, err)
			return
		}
		logger.Infof("package guard job %s before: packages=%v, states=%v", g.jobID, g.packages, g.baseline.states)
	})
}

func (g *upgradePackageGuard) verify() error {
	policy, err := g.policy("after")
	if err != nil || policy.Enabled == nil {
		logger.Warningf("package guard job %s: skipping comparison, final switch unavailable (%v)", g.jobID, err)
		return nil
	}
	if !*policy.Enabled || g.baseline == nil {
		logger.Infof("package guard job %s: skipping comparison, final enabled=%t, baseline available=%t", g.jobID, *policy.Enabled, g.baseline != nil)
		return nil
	}
	after, err := g.snapshot(g.packages)
	if err != nil {
		logger.Warningf("package guard job %s: skipping comparison, final state unavailable: %v", g.jobID, err)
		return nil
	}
	logger.Infof("package guard job %s after: packages=%v, states=%v", g.jobID, g.packages, after.states)
	if g.skipMarker() {
		logger.Infof("package guard job %s: skipping comparison because %s exists", g.jobID, packageGuardSkipPath)
		return nil
	}
	var lost []string
	for instance, before := range g.baseline.states {
		if before != "installed" || g.baseline.uncertainPackages[instance.name] || after.uncertainPackages[instance.name] {
			continue
		}
		status, exists := after.states[instance]
		if !exists || status == "not-installed" || status == "config-files" {
			lost = append(lost, instance.name+":"+instance.arch)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	sort.Strings(lost)
	logger.Warningf("package guard job %s: protected packages lost: %s", g.jobID, strings.Join(lost, ", "))
	return &system.JobError{
		ErrType:      system.ErrorProtectedPackagesLost,
		ErrDetail:    "Protected packages were removed during upgrade",
		IsCheckError: true,
	}
}

func guardSkipMarkerPresent(path string) bool {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || !guardRootManaged(dir) {
		return false
	}
	marker, err := os.Lstat(path)
	return err == nil && marker.Mode().IsRegular() && guardRootManaged(marker)
}

func guardRootManaged(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0 && info.Mode().Perm()&0022 == 0
}
