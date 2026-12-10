// SPDX-FileCopyrightText: 2018 - 2022 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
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
	// baselineRefreshBudget 一次基线包处理(执行全部条件脚本 + 安装模拟)的总预算,
	// 避免异常脚本或 apt 异常叠加拖死检查更新
	baselineRefreshBudget = 2 * time.Minute
	// baselineWaitDelay 进程被 kill 后等待输出管道关闭的上限,避免脚本留下的子进程持有 stdout 导致 Wait 挂住
	baselineWaitDelay = 2 * time.Second
	// baselineMaxOutputBytes 单个脚本保留的输出上限,超出部分丢弃,避免脚本刷输出打爆内存
	baselineMaxOutputBytes = 64 << 10
	// baselineMaxScripts 单次采集最多执行的条件脚本数量,用于约束最坏耗时
	baselineMaxScripts = 64
	// baselineAptPlanMaxOutputBytes 安装模拟输出上限;超出时无法完整解析移除/降级计划,
	// 按校验失败处理
	baselineAptPlanMaxOutputBytes = 4 << 20
)

// baselinePkgsCachePath 缓存上一次解析出的额外包,守护进程重启后仍可参与下载和安装。
// 增量更新(deepin-immutable-ctl)也直接读取该文件,路径与 JSON 数组格式属于对外契约。
// 提取为变量以便测试注入临时路径。
var baselinePkgsCachePath = "/var/lib/lastore/baseline_packages.json"

// baselineExtraPackagesListPath 是写给增量更新的行式包列表文件,每行一个包名。
// deepin-immutable-ctl 支持 --extra-package-list 时由 apt 层直接读取该文件;
// 提取为变量以便测试注入临时路径。
var baselineExtraPackagesListPath = system.BaselineExtraPackagesListPath

// baselinePkgNameRegexp 校验条件脚本输出的包名,避免非法包名导致 apt 命令失败
var baselinePkgNameRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]*$`)

// baselineScriptNameRegexp 校验条件脚本文件名,异常文件名只记录日志并跳过
var baselineScriptNameRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]*$`)

// extraPackagesCommandEnv 是额外包来源命令的固定环境:不继承守护进程的代理等环境变量,
// 并固定英文输出,基线条件脚本的 yes/no 结果不受本地化影响。
var extraPackagesCommandEnv = []string{
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	"HOME=/",
	"LANG=C",
	"LC_ALL=C",
}

// baselineAptCacheBin 与 baselineAptGetBin 提取为变量以便测试注入假 bin。
// apt-get 使用绝对路径:守护进程以 root 运行,不依赖 PATH。
var (
	baselineAptCacheBin = "apt-cache"
	baselineAptGetBin   = "/usr/bin/apt-get"
)

// 提取为变量以便测试注入,避免依赖真实的 dpkg 数据库和仓库索引。
var (
	baselinePkgInstalled = system.QueryPackageInstalled
	baselinePkgAvailable = queryBaselinePkgAvailable
)

// collectBaselineExtraPackagesFn 提取为变量以便测试注入下载/解压失败的场景
var collectBaselineExtraPackagesFn = collectBaselineExtraPackages

// collectBaselineExtraPackages 下载基线包,依次执行其中条件脚本,返回当前环境需要安装的包名。
// 条件脚本执行失败或输出不合法时跳过该脚本,不影响检查更新的主流程。
func collectBaselineExtraPackages(ctx context.Context) ([]string, error) {
	// 条件脚本需要执行,必须解压到可执行挂载点
	extractDir, err := downloadAndExtractDeb(baselinePkgName, debExtractRootPath)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(extractDir)

	return listBaselinePackages(ctx, filepath.Join(extractDir, baselineConditionsPath))
}

// listBaselinePackages 依次执行条件目录下的脚本,汇总当前环境需要的包名。
// 总预算耗尽时返回错误而不是部分列表:额外包列表必须是完整结论,否则安装内容会不一致。
func listBaselinePackages(ctx context.Context, conditionsDir string) ([]string, error) {
	scripts, err := listBaselineConditionScripts(conditionsDir)
	if err != nil {
		return nil, err
	}
	if len(scripts) > baselineMaxScripts {
		return nil, fmt.Errorf("baseline conditions contain %d scripts, more than the supported %d", len(scripts), baselineMaxScripts)
	}
	var pkgs []string
	for _, script := range scripts {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("baseline condition execution budget exceeded: %w", err)
		}
		pkg, ok := baselineConditionPackage(ctx, script)
		if !ok {
			continue
		}
		pkgs = append(pkgs, pkg)
	}
	// 最后一个脚本恰好耗尽预算时也要报错,否则会返回只包含前面脚本部分结论的列表
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("baseline condition execution budget exceeded: %w", err)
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
		if !baselineScriptNameRegexp.MatchString(entry.Name()) {
			logger.Warningf("baseline condition %q has an unexpected file name, skip", entry.Name())
			continue
		}
		scripts = append(scripts, filepath.Join(dir, entry.Name()))
	}
	// os.ReadDir 已按文件名排序
	return scripts, nil
}

// baselineConditionPackage 执行单个条件脚本,返回该环境需要的包名。
func baselineConditionPackage(ctx context.Context, script string) (string, bool) {
	logger.Debugf("run baseline condition script %q sha256=%s", script, baselineScriptDigest(script))

	out, err := runBaselineScript(ctx, script, baselineCmdCheck)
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

	out, err = runBaselineScript(ctx, script, baselineCmdName)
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

// runBaselineScript 在受限条件下执行一个条件脚本:
// 单脚本超时 + 独立进程组(超时杀掉全部子进程) + 管道关闭兜底 + 输出上限 + 固定环境。
func runBaselineScript(ctx context.Context, script string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, baselineScriptTimeout)
	defer cancel()
	return runExtraPackagesCommand(ctx, script, args...)
}

// runExtraPackagesCommand 是基线条件脚本与 utcs 共用的受限执行封装:
// 固定环境 + 根目录工作路径 + 独立进程组(超时杀掉全部子进程) + 管道关闭兜底 + 输出上限。
// 超时由调用方通过 ctx 控制。
func runExtraPackagesCommand(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204
	cmd.Env = extraPackagesCommandEnv
	cmd.Dir = "/"
	// 条件脚本可能自己再起子进程,超时时必须杀掉整个进程组
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	// 即使有子进程逃出进程组并持有 stdout,也不能让 Wait 永久阻塞
	cmd.WaitDelay = baselineWaitDelay

	outBuf := &baselineLimitedBuffer{limit: baselineMaxOutputBytes}
	errBuf := &baselineLimitedBuffer{limit: baselineMaxOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	err := cmd.Run()
	if outBuf.truncated || errBuf.truncated {
		logger.Warningf("extra package command %q output exceeded %d bytes, truncated", name, baselineMaxOutputBytes)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("%v (context: %v), stderr: %s", err, ctxErr, strings.TrimSpace(errBuf.String()))
		}
		return "", fmt.Errorf("%v, stderr: %s", err, strings.TrimSpace(errBuf.String()))
	}
	return strings.TrimSpace(outBuf.String()), nil
}

// baselineLimitedBuffer 只保留前 limit 字节,超出部分丢弃,避免脚本刷输出打爆内存。
// 必须始终返回 len(p),否则 os/exec 的管道拷贝会以 short write 失败。
type baselineLimitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *baselineLimitedBuffer) Write(p []byte) (int, error) {
	if remaining := b.limit - b.buf.Len(); remaining > 0 {
		if len(p) <= remaining {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remaining])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *baselineLimitedBuffer) String() string {
	return b.buf.String()
}

// baselineScriptDigest 返回条件脚本的 sha256,用于审计日志。
func baselineScriptDigest(path string) string {
	file, err := os.Open(path) // #nosec G304
	if err != nil {
		return ""
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err = io.Copy(hasher, file); err != nil {
		return ""
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

// filterExtraPackages 去掉本地已安装以及系统仓库中不存在候选版本的包。
// dist-upgrade 不会自动安装非依赖关系的新包,这里挑选出的包需要显式加入更新列表和 apt 命令参数,
// 因此必须过滤掉后续 apt 命令无法处理的包名。
func filterExtraPackages(pkgs []string) []string {
	var result []string
	for _, pkg := range strv.Strv(pkgs).Uniq() {
		if baselinePkgInstalled(pkg) {
			logger.Debugf("extra package %q is installed, skip", pkg)
			continue
		}
		if !baselinePkgAvailable(pkg) {
			logger.Warningf("extra package %q has no candidate in system source, skip", pkg)
			continue
		}
		result = append(result, pkg)
	}
	return result
}

// baselineAptSourceArgs 返回把 apt 限制到系统更新仓库的选项。
func baselineAptSourceArgs() ([]string, error) {
	sourcePath := system.GetCategorySourceMap()[system.SystemUpdate]
	info, err := os.Stat(sourcePath)
	if err != nil {
		return nil, fmt.Errorf("stat system update source %q failed: %w", sourcePath, err)
	}
	if info.IsDir() {
		return []string{"-o", "Dir::Etc::sourcelist=/dev/null", "-o", "Dir::Etc::SourceParts=" + sourcePath}, nil
	}
	return []string{"-o", "Dir::Etc::sourcelist=" + sourcePath, "-o", "Dir::Etc::SourceParts=/dev/null"}, nil
}

// queryBaselinePkgAvailable 检查包在系统更新仓库中是否存在可安装的候选版本。
func queryBaselinePkgAvailable(pkg string) bool {
	sourceArgs, err := baselineAptSourceArgs()
	if err != nil {
		logger.Warning(err)
		return false
	}
	args := append([]string{"-c", system.LastoreAptV2CommonConfPath}, sourceArgs...)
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

// simulateBaselineAptPlan 运行与安装阶段一致的 apt-get dist-upgrade 模拟,返回计划中
// 要移除/降级的包。模拟限制在系统更新仓库,与额外包的来源一致。
func simulateBaselineAptPlan(ctx context.Context, pkgs []string) (removed, downgraded []string, err error) {
	sourceArgs, err := baselineAptSourceArgs()
	if err != nil {
		return nil, nil, err
	}
	args := append([]string{"-c", system.LastoreAptV2CommonConfPath, "-o", "Debug::NoLocking=1"}, sourceArgs...)
	args = append(args, "dist-upgrade", "-s")
	args = append(args, pkgs...)

	cmd := exec.CommandContext(ctx, baselineAptGetBin, args...) // #nosec G204
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	// apt 可能留下持有输出管道的子进程,超时时不能让 Wait 永久阻塞
	cmd.WaitDelay = baselineWaitDelay
	outBuf := &baselineLimitedBuffer{limit: baselineAptPlanMaxOutputBytes}
	errBuf := &baselineLimitedBuffer{limit: baselineAptPlanMaxOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf
	if err = cmd.Run(); err != nil {
		return nil, nil, fmt.Errorf("%v, stderr: %s", err, strings.TrimSpace(errBuf.String()))
	}
	if outBuf.truncated {
		// 输出被截断时看不到完整的移除/降级计划,无法判断副作用
		return nil, nil, fmt.Errorf("apt plan output exceeds %d bytes", baselineAptPlanMaxOutputBytes)
	}
	removed, downgraded = parseBaselineAptPlan(outBuf.String())
	return removed, downgraded, nil
}

// parseBaselineAptPlan 解析 apt-get -s 输出中的移除/降级段落。
// 段落以列 0 的标题行开始,后面是缩进的包名行,遇到空行或非缩进行结束。
func parseBaselineAptPlan(output string) (removed, downgraded []string) {
	const (
		removedHeader    = "The following packages will be REMOVED:"
		downgradedHeader = "The following packages will be DOWNGRADED:"
	)
	var section *[]string
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, removedHeader):
			section = &removed
			continue
		case strings.HasPrefix(trimmed, downgradedHeader):
			section = &downgraded
			continue
		}
		if section == nil {
			continue
		}
		if trimmed == "" || trimmed == line {
			// 空行或列 0 的其它提示行:当前段落结束
			section = nil
			continue
		}
		for _, field := range strings.Fields(trimmed) {
			// 包名后面可能跟 "(旧版本 => 新版本)" 的注释,注释开始后忽略
			if strings.HasPrefix(field, "(") || field == "=>" {
				break
			}
			*section = append(*section, field)
		}
	}
	return removed, downgraded
}

// baselinePlanDifference 返回 pkgs 中不在 baseline 里的包(去重并排序)。
func baselinePlanDifference(pkgs, baseline []string) []string {
	baselineSet := make(map[string]struct{}, len(baseline))
	for _, pkg := range baseline {
		baselineSet[pkg] = struct{}{}
	}
	diffSet := make(map[string]struct{})
	var diff []string
	for _, pkg := range pkgs {
		if _, ok := baselineSet[pkg]; ok {
			continue
		}
		if _, ok := diffSet[pkg]; ok {
			continue
		}
		diffSet[pkg] = struct{}{}
		diff = append(diff, pkg)
	}
	slices.Sort(diff)
	return diff
}

// checkExtraPackagesInstallable 用与安装阶段一致的 apt-get dist-upgrade 模拟,确认
// coreList 与额外包(基线包 + utcs)能一起安装。额外包只允许来自系统更新仓库,模拟也必须限制在该仓库,否则
// 商店/安全仓库提供的依赖会让模拟通过,而真实 job 的受限源仍会失败。
// 只按系统更新仓库模拟:依赖其它仓库才能安装的额外包会被保守丢弃。
// 除了可求解,还对比不带额外包的计划:额外包让计划新增移除或降级时同样丢弃,
// 避免"能求解但会删掉已安装包"的额外包进入安装阶段。
func checkExtraPackagesInstallable(ctx context.Context, coreList, extraPackages []string) bool {
	if len(extraPackages) == 0 {
		return true
	}

	baseRemoved, baseDowngraded, err := simulateBaselineAptPlan(ctx, coreList)
	if err != nil {
		logger.Warningf("simulate the system update plan for extra packages failed: %v, treat as empty", err)
		return false
	}
	pkgs := make([]string, 0, len(coreList)+len(extraPackages))
	pkgs = append(pkgs, coreList...)
	pkgs = append(pkgs, extraPackages...)
	removed, downgraded, err := simulateBaselineAptPlan(ctx, pkgs)
	if err != nil {
		logger.Warningf("simulate install of extra packages %v failed, drop them: %v", extraPackages, err)
		return false
	}
	added := baselinePlanDifference(removed, baseRemoved)
	added = append(added, baselinePlanDifference(downgraded, baseDowngraded)...)
	if len(added) > 0 {
		slices.Sort(added)
		logger.Warningf("extra packages %v would remove or downgrade %v beyond the system update plan, drop them",
			extraPackages, added)
		return false
	}
	return true
}

// saveExtraPackages 缓存额外包列表,供没有重新检查更新时(如守护进程重启后)继续使用。
// 空列表写成 [],表示本轮检查的权威结论是"没有额外包",而不是保留上一次的缓存。
func saveExtraPackages(pkgs []string) error {
	if pkgs == nil {
		pkgs = []string{}
	}
	content, err := json.Marshal(pkgs)
	if err != nil {
		return err
	}
	if err = utils.WriteFileAtomic(baselinePkgsCachePath, content, 0644); err != nil {
		return err
	}
	// 同步写增量更新用的行式列表,保证两个文件内容一致
	if err = writeExtraPackagesList(pkgs); err != nil {
		logger.Warningf("write baseline package list file failed: %v", err)
		return err
	}
	return nil
}

// writeExtraPackagesList 把额外包写成增量更新需要的行式列表。
func writeExtraPackagesList(pkgs []string) error {
	var content string
	if len(pkgs) > 0 {
		content = strings.Join(pkgs, "\n") + "\n"
	}
	return utils.WriteFileAtomic(baselineExtraPackagesListPath, []byte(content), 0644)
}

func loadExtraPackages() []string {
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

// refreshExtraPackages 以远端基线包和本机 utcs 为准重新解析额外包,并在采集阶段校验可安装性。
// 检查更新期间采集结果是本轮的权威列表:获取失败、采集预算耗尽、列表不合法或不可安装时都置空并落盘为空,
// 不沿用上一次的缓存;缓存只用于检查更新完成到下载/安装之间的守护进程重启。
func (m *Manager) refreshExtraPackages() {
	// 先清空内存列表,避免检查过程中状态/大小查询还在使用上一次的额外包
	m.setExtraPackages(nil)

	// 各来源的采集与安装模拟共享同一个总预算,避免最坏耗时叠加
	ctx, cancel := context.WithTimeout(context.Background(), baselineRefreshBudget)
	defer cancel()

	pkgs, err := collectExtraPackagesFn(ctx)
	if err != nil {
		logger.Warningf("collect extra packages failed: %v, treat as empty", err)
		pkgs = nil
	} else {
		pkgs = filterExtraPackages(pkgs)
		if !checkExtraPackagesInstallable(ctx, m.coreList, pkgs) {
			logger.Warningf("extra packages %v are not installable, treat as empty", pkgs)
			pkgs = nil
		}
	}
	if err = saveExtraPackages(pkgs); err != nil {
		logger.Warningf("save extra packages failed: %v", err)
	}
	m.setExtraPackages(pkgs)
	logger.Infof("extra packages: %v", pkgs)
}

// loadCachedExtraPackages 使用上次检查成功时缓存并通过校验的额外包列表,不发起下载,
// 也不再重新过滤:启动时若源临时不可用,重新过滤会把列表误删,失去缓存的意义。
func (m *Manager) loadCachedExtraPackages() {
	pkgs := loadExtraPackages()
	m.setExtraPackages(pkgs)
	// 同步行式列表,保证重启后传给增量更新的文件与缓存一致
	if err := writeExtraPackagesList(pkgs); err != nil {
		logger.Warningf("write extra package list file failed: %v", err)
	}
	logger.Infof("cached extra packages: %v", pkgs)
}

// clearExtraPackages 同步清空内存与缓存中的额外包列表,让列表、大小、下载和安装
// 都回退到不带额外包的状态。
func (m *Manager) clearExtraPackages() {
	m.setExtraPackages(nil)
	if err := saveExtraPackages(nil); err != nil {
		logger.Warningf("clear extra packages cache failed: %v", err)
	}
}

func (m *Manager) setExtraPackages(pkgs []string) {
	m.extraPackagesMu.Lock()
	m.extraPackages = pkgs
	m.extraPackagesMu.Unlock()
}

func (m *Manager) getExtraPackages() []string {
	m.extraPackagesMu.RLock()
	defer m.extraPackagesMu.RUnlock()
	return slices.Clone(m.extraPackages)
}

// distUpgradePackages 返回 dist-upgrade 需要显式指定的包列表:coreList 与额外包。
// dist-upgrade 不会自动安装非依赖关系的新包,各来源挑选出的额外包必须显式列出才会被安装。
// 额外包(无论来自基线包还是 utcs)都必须在系统更新仓库有候选版本(采集阶段已校验),
// 因此只有 mode 包含 SystemUpdate 时才带上:其余模式的 apt 命令被限制在其他仓库,
// 带上会以 "Unable to locate package" 中止整条升级。
// coreList 里的包已安装,apt 可从 dpkg status 定位,不受仓库限制影响。
func (m *Manager) distUpgradePackages(mode system.UpdateType) []string {
	extraPkgs := m.getExtraPackages()
	pkgs := make([]string, 0, len(m.coreList)+len(extraPkgs))
	pkgs = append(pkgs, m.coreList...)
	if mode&system.SystemUpdate != 0 {
		pkgs = append(pkgs, extraPkgs...)
	}
	return strv.Strv(pkgs).Uniq()
}

// systemUpdateQueryPackages 返回按更新类型查询大小/模拟升级时需要显式指定的包。
// 额外包来自系统更新仓库,只有包含系统更新时才带上;其余类型(coreList 也不适用)不带,
// 否则 apt 会因该仓库里没有这些包而报 "Unable to locate package"。
func (m *Manager) systemUpdateQueryPackages(mode system.UpdateType) []string {
	if mode&system.SystemUpdate == 0 {
		return nil
	}
	return m.distUpgradePackages(mode)
}
