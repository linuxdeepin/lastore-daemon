package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
)

const (
	packageGuardSkipPath        = "/run/lastore/skip-package-guard-check"
	packageGuardPolicyDirectory = "/etc/deepin/package-guard/protected-packages.d"
)

var (
	guardPackageName  = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)
	guardArchitecture = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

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
	readEnabled  func() (bool, error)
	loadPackages func() []string
	snapshot     func([]string) (*guardSnapshot, error)
	skipMarker   func() bool
}

func newUpgradePackageGuard(jobID string, readEnabled func() (bool, error)) *upgradePackageGuard {
	g := &upgradePackageGuard{jobID: jobID}
	g.readEnabled = readEnabled
	g.loadPackages = func() []string {
		return loadGuardPackageLists(packageGuardPolicyDirectory, func(message string) {
			logger.Warningf("package guard job %s before policy: %s", jobID, message)
		})
	}
	g.snapshot = g.readSnapshot
	g.skipMarker = func() bool { return guardSkipMarkerPresent(packageGuardSkipPath) }
	return g
}

func (g *upgradePackageGuard) enabled(phase string) bool {
	enabled, err := g.readEnabled()
	if err != nil {
		logger.Warningf("package guard job %s %s policy: %v", g.jobID, phase, err)
		return false
	}
	return enabled
}

func loadGuardPackageLists(directory string, warn func(string)) []string {
	dir, err := os.OpenFile(directory, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		warn(fmt.Sprintf("%s: %v", directory, err))
		return nil
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		warn(fmt.Sprintf("%s: %v", directory, err))
		return nil
	}
	packages := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		if name == ".list" || !strings.HasSuffix(name, ".list") || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(directory, name)
		text, err := readGuardPackageList(dir, name)
		if err != nil {
			warn(fmt.Sprintf("%s: %v", path, err))
			continue
		}
		for index, line := range strings.Split(text, "\n") {
			name := strings.TrimSpace(line)
			if name == "" || strings.HasPrefix(name, "#") {
				continue
			}
			if !guardPackageName.MatchString(name) {
				warn(fmt.Sprintf("%s: ignoring invalid package name on line %d: %q", path, index+1, name))
				continue
			}
			packages[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(packages))
	for name := range packages {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func readGuardPackageList(dir *os.File, name string) (string, error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	encoded, err := io.ReadAll(file)
	if err != nil {
		return "", err
	}
	// Match the whitespace accepted by Python's bytes.split().
	compact := encoded[:0]
	for _, b := range encoded {
		if b != ' ' && (b < '\t' || b > '\r') {
			compact = append(compact, b)
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(string(compact))
	if err != nil {
		return "", fmt.Errorf("invalid Base64: %w", err)
	}
	if !utf8.Valid(decoded) {
		return "", fmt.Errorf("invalid UTF-8")
	}
	return string(decoded), nil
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
			warn(fmt.Sprintf("cannot identify the package in dpkg-query record %q", line))
			continue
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
		enabled := g.enabled("before")
		if enabled {
			g.packages = g.loadPackages()
		}
		if !enabled || len(g.packages) == 0 {
			logger.Infof("package guard job %s: skipping baseline, enabled=%t, protected packages=%v", g.jobID, enabled, g.packages)
			return
		}
		baseline, err := g.snapshot(g.packages)
		if err != nil {
			logger.Warningf("package guard job %s: skipping baseline for %v: %v", g.jobID, g.packages, err)
			return
		}
		g.baseline = baseline
		logger.Infof("package guard job %s before: packages=%v, states=%v", g.jobID, g.packages, g.baseline.states)
	})
}

func (g *upgradePackageGuard) verify() error {
	enabled := g.enabled("after")
	if !enabled || g.baseline == nil {
		logger.Infof("package guard job %s: skipping comparison, final enabled=%t, baseline available=%t", g.jobID, enabled, g.baseline != nil)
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
	lostPackages := strings.Join(lost, ", ")
	logger.Warningf("package guard job %s: protected packages lost: %s", g.jobID, lostPackages)
	return &system.JobError{
		ErrType:      system.ErrorProtectedPackagesLost,
		ErrDetail:    fmt.Sprintf("Protected packages missing after upgrade: %s", lostPackages),
		IsCheckError: true,
	}
}

func guardSkipMarkerPresent(path string) bool {
	return checkGuardSkipMarker(path, os.Lstat)
}

func checkGuardSkipMarker(path string, lstat func(string) (os.FileInfo, error)) bool {
	dir, err := lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || !guardRootManaged(dir) {
		return false
	}
	marker, err := lstat(path)
	return err == nil && marker.Mode().IsRegular() && guardRootManaged(marker)
}

func guardRootManaged(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0 && info.Mode().Perm()&0022 == 0
}
