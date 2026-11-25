// SPDX-FileCopyrightText: 2018 - 2022 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/linuxdeepin/go-lib/strv"
	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/linuxdeepin/lastore-daemon/src/internal/utils"
)

const (
	// baselinePkgName 提供环境条件脚本的基线包,检查更新前从系统更新仓库下载
	baselinePkgName = "deepin-system-baseline"
	// baselineConditionsPath 基线包解压后条件脚本所在目录
	baselineConditionsPath = "usr/share/deepin-system-baseline/conditions"
	// 条件脚本规范:name 输出包名,check 输出当前环境是否需要该包
	baselineCmdName  = "name"
	baselineCmdCheck = "check"
	// baselineCheckYes 条件脚本 check 命令输出 yes 时该包加入更新流程,输出 no 表示不需要。
	// 结果固定为英文,脚本输出不受本地化影响。
	baselineCheckYes = "yes"
	baselineCheckNo  = "no"
	// baselineScriptTimeout 单个条件脚本的执行超时,避免脚本异常导致检查更新长时间阻塞
	baselineScriptTimeout = 30 * time.Second
)

// baselinePkgsCachePath 缓存上一次解析出的额外包,守护进程重启后仍可参与下载和安装。
// 提取为变量以便测试注入临时路径。
var baselinePkgsCachePath = "/var/lib/lastore/baseline_packages.json"

// baselinePkgNameRegexp 校验条件脚本输出的包名,避免非法包名导致 apt 命令失败
var baselinePkgNameRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]*$`)

// baselineAptCacheBin 提取为变量以便测试注入假 bin
var baselineAptCacheBin = "apt-cache"

// 提取为变量以便测试注入,避免依赖真实的 dpkg 数据库和仓库索引。
var (
	baselinePkgInstalled = system.QueryPackageInstalled
	baselinePkgAvailable = queryBaselinePkgAvailable
)

// collectBaselineExtraPackages 下载基线包,依次执行其中条件脚本,返回当前环境需要安装的包名。
// 条件脚本执行失败或输出不合法时跳过该脚本,不影响检查更新的主流程。
func collectBaselineExtraPackages() ([]string, error) {
	// 条件脚本需要执行,必须解压到可执行挂载点
	extractDir, err := downloadAndExtractDeb(baselinePkgName, debExtractRootPath)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(extractDir)

	return listBaselinePackages(filepath.Join(extractDir, baselineConditionsPath))
}

// listBaselinePackages 依次执行条件目录下的脚本,汇总当前环境需要的包名。
func listBaselinePackages(conditionsDir string) ([]string, error) {
	scripts, err := listBaselineConditionScripts(conditionsDir)
	if err != nil {
		return nil, err
	}
	var pkgs []string
	for _, script := range scripts {
		pkg, ok := baselineConditionPackage(script)
		if !ok {
			continue
		}
		pkgs = append(pkgs, pkg)
	}
	return strv.Strv(pkgs).Uniq(), nil
}

// listBaselineConditionScripts 返回条件目录下可执行的条件脚本,按文件名排序执行。
func listBaselineConditionScripts(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			logger.Debugf("baseline conditions dir %q not found", dir)
			return nil, nil
		}
		return nil, err
	}
	var scripts []string
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			logger.Warningf("stat baseline condition %q failed: %v", entry.Name(), err)
			continue
		}
		// 只执行可执行的普通文件,配置文件和符号链接不处理
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			logger.Debugf("baseline condition %q is not an executable file, skip", entry.Name())
			continue
		}
		scripts = append(scripts, filepath.Join(dir, entry.Name()))
	}
	// os.ReadDir 已按文件名排序
	return scripts, nil
}

// baselineConditionPackage 执行单个条件脚本,返回该环境需要的包名。
func baselineConditionPackage(script string) (string, bool) {
	out, err := runBaselineScript(script, baselineCmdCheck)
	if err != nil {
		logger.Warningf("run baseline script %q %v failed: %v", script, baselineCmdCheck, err)
		return "", false
	}
	// 结果大小写不敏感,避免脚本因大小写差异被判定为无效
	switch strings.ToLower(out) {
	case baselineCheckYes:
	case baselineCheckNo:
		return "", false
	default:
		logger.Warningf("baseline script %q %v output %q is neither %q nor %q, skip", script, baselineCmdCheck, out, baselineCheckYes, baselineCheckNo)
		return "", false
	}

	out, err = runBaselineScript(script, baselineCmdName)
	if err != nil {
		logger.Warningf("run baseline script %q %v failed: %v", script, baselineCmdName, err)
		return "", false
	}
	if !baselinePkgNameRegexp.MatchString(out) {
		logger.Warningf("baseline script %q %v output invalid package name %q, skip", script, baselineCmdName, out)
		return "", false
	}
	return out, true
}

func runBaselineScript(script string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), baselineScriptTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, script, args...) // #nosec G204
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		return "", fmt.Errorf("%v, stderr: %s", err, strings.TrimSpace(errBuf.String()))
	}
	return strings.TrimSpace(outBuf.String()), nil
}

// filterBaselinePackages 去掉本地已安装以及系统仓库中不存在候选版本的包。
// dist-upgrade 不会自动安装非依赖关系的新包,这里挑选出的包需要显式加入更新列表和 apt 命令参数,
// 因此必须过滤掉后续 apt 命令无法处理的包名。
func filterBaselinePackages(pkgs []string) []string {
	var result []string
	for _, pkg := range strv.Strv(pkgs).Uniq() {
		if baselinePkgInstalled(pkg) {
			logger.Debugf("baseline package %q is installed, skip", pkg)
			continue
		}
		if !baselinePkgAvailable(pkg) {
			logger.Warningf("baseline package %q has no candidate in system source, skip", pkg)
			continue
		}
		result = append(result, pkg)
	}
	return result
}

// queryBaselinePkgAvailable 检查包在系统更新仓库中是否存在可安装的候选版本。
func queryBaselinePkgAvailable(pkg string) bool {
	sourcePath := system.GetCategorySourceMap()[system.SystemUpdate]
	args := []string{"-c", system.LastoreAptV2CommonConfPath}
	info, err := os.Stat(sourcePath)
	if err != nil {
		logger.Warning(err)
		return false
	}
	if info.IsDir() {
		args = append(args, "-o", "Dir::Etc::sourcelist=/dev/null", "-o", "Dir::Etc::SourceParts="+sourcePath)
	} else {
		args = append(args, "-o", "Dir::Etc::sourcelist="+sourcePath, "-o", "Dir::Etc::SourceParts=/dev/null")
	}
	// 必须用裸包名查询,不能限定本机架构:apt 认为"可安装"的判据是包在
	// 任一已启用架构(本机架构 + dpkg 外来架构,如 amd64 机器上的 i386)上有候选版本,
	// dist-upgrade 会自动选中该架构安装。限定 :<本机架构> 会把只发布 i386 的包误判为不可用。
	// 反之,只发布未启用架构(如 amd64 机器上的 arm64)的包,裸名查询本就返回空,会被过滤。
	args = append(args, "policy", "--", pkg)

	cmd := exec.Command(baselineAptCacheBin, args...) // #nosec G204
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		logger.Warningf("query baseline package %q policy failed: %v", pkg, err)
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Candidate:") {
			continue
		}
		return !strings.Contains(line, "(none)")
	}
	return false
}

// saveBaselineExtraPackages 缓存额外包列表,供没有重新检查更新时(如守护进程重启后)继续使用。
func saveBaselineExtraPackages(pkgs []string) error {
	content, err := json.Marshal(pkgs)
	if err != nil {
		return err
	}
	return utils.WriteFileAtomic(baselinePkgsCachePath, content, 0644)
}

func loadBaselineExtraPackages() []string {
	content, err := os.ReadFile(baselinePkgsCachePath)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warning(err)
		}
		return nil
	}
	var pkgs []string
	err = json.Unmarshal(content, &pkgs)
	if err != nil {
		logger.Warning(err)
		return nil
	}
	return pkgs
}

// refreshBaselineExtraPackages 重新下载并解析基线包,更新需要额外参与更新流程的包列表。
// 解析失败时沿用上一次的缓存结果,避免一次下载失败导致已选择的额外包丢失。
func (m *Manager) refreshBaselineExtraPackages() {
	pkgs, err := collectBaselineExtraPackages()
	if err != nil {
		logger.Warningf("collect baseline extra packages failed: %v, use cached list", err)
		pkgs = loadBaselineExtraPackages()
	}
	pkgs = filterBaselinePackages(pkgs)
	err = saveBaselineExtraPackages(pkgs)
	if err != nil {
		logger.Warningf("save baseline extra packages failed: %v", err)
	}
	m.setBaselineExtraPackages(pkgs)
	logger.Infof("baseline extra packages: %v", pkgs)
}

// loadCachedBaselineExtraPackages 使用上次成功解析并缓存的额外包列表,不发起下载。
func (m *Manager) loadCachedBaselineExtraPackages() {
	pkgs := filterBaselinePackages(loadBaselineExtraPackages())
	m.setBaselineExtraPackages(pkgs)
	logger.Infof("cached baseline extra packages: %v", pkgs)
}

func (m *Manager) setBaselineExtraPackages(pkgs []string) {
	m.baselineMu.Lock()
	m.baselineExtraPackages = pkgs
	m.baselineMu.Unlock()
}

func (m *Manager) getBaselineExtraPackages() []string {
	m.baselineMu.RLock()
	defer m.baselineMu.RUnlock()
	return slices.Clone(m.baselineExtraPackages)
}

// distUpgradePackages 返回 dist-upgrade 需要显式指定的包列表:coreList 与基线额外包。
// dist-upgrade 不会自动安装非依赖关系的新包,基线包挑选出的额外包必须显式列出才会被安装。
func (m *Manager) distUpgradePackages() []string {
	extraPkgs := m.getBaselineExtraPackages()
	pkgs := make([]string, 0, len(m.coreList)+len(extraPkgs))
	pkgs = append(pkgs, m.coreList...)
	pkgs = append(pkgs, extraPkgs...)
	return strv.Strv(pkgs).Uniq()
}

// systemUpdateQueryPackages 返回按更新类型查询大小/模拟升级时需要显式指定的包。
// 额外包来自系统更新仓库,只有包含系统更新时才带上;其余类型(coreList 也不适用)不带,
// 否则 apt 会因该仓库里没有这些包而报 "Unable to locate package"。
func (m *Manager) systemUpdateQueryPackages(mode system.UpdateType) []string {
	if mode&system.SystemUpdate == 0 {
		return nil
	}
	return m.distUpgradePackages()
}
