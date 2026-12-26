// SPDX-FileCopyrightText: 2026 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/linuxdeepin/go-lib/strv"
)

const (
	// utcsListPackagesArg 让 utcs 只输出当前环境需要安装的 deb 包,不执行任何安装动作
	utcsListPackagesArg = "--list-packages"
	// utcsHelpArg 用于探测已安装的 utcs 是否支持 utcsListPackagesArg。
	// 支持该参数的 utcs 会把它列在 --help 的输出里。
	utcsHelpArg = "--help"
	// utcsListPackagesTimeout utcs 采集(能力探测 + 包列表)的总超时(5 分钟),
	// 避免命令异常阻塞检查更新
	utcsListPackagesTimeout = 5 * time.Minute
	// utcsMaxPackages utcs 单次输出保留的包名上限,超出说明输出异常,整条来源丢弃。
	// utcs 的规则数量有限,正常输出远小于该值。
	utcsMaxPackages = 512
)

// utcsBin utcs 的可执行文件路径,提取为变量以便测试注入假的 utcs。
// utcs 是 Architecture: amd64 的包,未安装(如非 x86 平台)时该来源直接跳过。
var utcsBin = "/usr/sbin/utcs"

// collectUtcsExtraPackagesFn 提取为变量以便测试注入 utcs 失败等场景
var collectUtcsExtraPackagesFn = collectUtcsExtraPackages

// collectExtraPackagesFn 汇总所有来源的额外包,提取为变量以便测试注入整体采集失败
var collectExtraPackagesFn = collectExtraPackages

// collectExtraPackages 汇总当前环境需要额外安装的包:远端基线包与本机 utcs。
// 两个来源相互独立:任一来源失败只丢弃该来源的结果,另一来源仍然生效;
// 只有全部来源都失败时才返回错误,由调用方按空列表处理。
// 例外是采集上下文被取消:此时本轮没有完整结论,无论已经拿到几个来源的结果都返回错误,
// 不能把"没来得及评估的来源"当成"不需要",避免同一件事在采集前后半段出现两种语义。
func collectExtraPackages(ctx context.Context) ([]string, error) {
	if err := checkExtraPackagesContext(ctx); err != nil {
		return nil, err
	}

	baselinePkgs, baselineErr := collectBaselineExtraPackagesFn(ctx)
	if baselineErr != nil {
		logger.Warningf("collect baseline extra packages failed: %v", baselineErr)
	}

	// 上下文已取消时不再启动第二个来源,直接按失败处理
	if err := checkExtraPackagesContext(ctx); err != nil {
		return nil, err
	}

	utcsPkgs, utcsErr := collectUtcsExtraPackagesFn(ctx)
	if utcsErr != nil {
		logger.Warningf("collect utcs extra packages failed: %v", utcsErr)
	}

	// 第二个来源执行期间可能被取消:同样不能只交回基线包的结果
	if err := checkExtraPackagesContext(ctx); err != nil {
		return nil, err
	}

	if baselineErr != nil && utcsErr != nil {
		return nil, fmt.Errorf("all extra package sources failed, baseline: %v, utcs: %v", baselineErr, utcsErr)
	}
	return strv.Strv(append(baselinePkgs, utcsPkgs...)).Uniq(), nil
}

// checkExtraPackagesContext 检查采集上下文是否已取消。
// 额外包列表必须是完整结论:取消可能意味着某个来源没有评估完,不能交回部分列表。
func checkExtraPackagesContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("extra package collection canceled: %w", err)
	}
	return nil
}

// collectUtcsExtraPackages 调用本机 utcs --list-packages,返回当前硬件环境需要安装的 deb 包。
// utcs 未安装、或安装的版本不支持 --list-packages 时返回空列表且不报错:该来源是可选的,
// 缺失不能影响基线包来源。
// 必须先探测 --help:老版本 utcs 不校验 getopt 的返回值,收到未知参数后仍会继续执行完整的
// 装机动作流程,直接传 --list-packages 会在检查更新期间真的安装驱动、修改 grub 配置。
// 命令只读运行:--list-packages 只输出包名,不做任何安装动作。
func collectUtcsExtraPackages(ctx context.Context) ([]string, error) {
	if _, err := os.Stat(utcsBin); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			logger.Debugf("utcs %q not found, skip utcs extra packages", utcsBin)
			return nil, nil
		}
		return nil, fmt.Errorf("stat utcs %q failed: %w", utcsBin, err)
	}

	ctx, cancel := context.WithTimeout(ctx, utcsListPackagesTimeout)
	defer cancel()

	// 探测失败或帮助信息里没有该参数时按"来源关闭"处理,不能冒险把未知参数交给老版本 utcs
	if !utcsSupportsListPackages(ctx) {
		logger.Debugf("utcs %q does not advertise %s, skip utcs extra packages", utcsBin, utcsListPackagesArg)
		return nil, nil
	}

	out, err := runExtraPackagesCommand(ctx, utcsBin, utcsListPackagesArg)
	if err != nil {
		return nil, fmt.Errorf("run utcs %s failed: %w", utcsListPackagesArg, err)
	}

	pkgs := parseUtcsPackageList(out)
	if len(pkgs) > utcsMaxPackages {
		return nil, fmt.Errorf("utcs %s returned %d packages, more than the supported %d",
			utcsListPackagesArg, len(pkgs), utcsMaxPackages)
	}
	return pkgs, nil
}

// utcsSupportsListPackages 通过 --help 的输出判断已安装的 utcs 是否支持 --list-packages。
// 老版本 utcs 收到未知参数不会退出,而是继续执行完整的装机动作流程,所以这个探测是
// 调用 --list-packages 前的必要保护;探测本身失败(命令异常、帮助写到了 stderr 等)
// 同样视为不支持,宁可少装也不触发副作用。
func utcsSupportsListPackages(ctx context.Context) bool {
	out, err := runExtraPackagesCommand(ctx, utcsBin, utcsHelpArg)
	if err != nil {
		logger.Debugf("probe utcs %s failed: %v, skip utcs extra packages", utcsHelpArg, err)
		return false
	}
	return strings.Contains(out, utcsListPackagesArg)
}

// parseUtcsPackageList 解析 utcs --list-packages 的行式输出:每行一个 deb 包名。
// 空行与 # 注释被忽略;非法包名记录日志后跳过,单个坏行既不能丢弃整个列表,
// 也不能让非法包名进入 apt 命令行。
func parseUtcsPackageList(out string) []string {
	var pkgs []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		if !baselinePkgNameRegexp.MatchString(name) {
			logger.Warningf("utcs %s output invalid package name %q, skip", utcsListPackagesArg, name)
			continue
		}
		pkgs = append(pkgs, name)
	}
	return strv.Strv(pkgs).Uniq()
}
