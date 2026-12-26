// SPDX-FileCopyrightText: 2018 - 2022 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package apt

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/linuxdeepin/lastore-daemon/src/internal/utils"

	"github.com/linuxdeepin/go-lib/log"
)

var logger = log.NewLogger("lastore/apt")

// downloadRetries 下载任务失败时由apt内部自动重试的次数(仅纯下载命令,即不会执行dpkg的install -d/dist-upgrade -d)
const downloadRetries = 5

func (p *APTSystem) AddCMD(cmd *system.Command) {
	if _, ok := p.CmdSet[cmd.JobId]; ok {
		logger.Warningf("APTSystem AddCMD: exist cmd %q\n", cmd.JobId)
		return
	}
	logger.Infof("APTSystem AddCMD: %v\n", cmd)
	p.CmdSet[cmd.JobId] = cmd
}
func (p *APTSystem) RemoveCMD(id string) {
	c, ok := p.CmdSet[id]
	if !ok {
		logger.Warningf("APTSystem RemoveCMD with invalid Id=%q\n", id)
		return
	}
	logger.Infof("APTSystem RemoveCMD: %v (exitCode:%d)\n", c, c.ExitCode)
	delete(p.CmdSet, id)
}
func (p *APTSystem) FindCMD(id string) *system.Command {
	return p.CmdSet[id]
}

func createCommandLine(cmdType string, cmdArgs []string) *exec.Cmd {
	var args = []string{"-y"}

	options := map[string]string{
		"APT::Status-Fd": "3",
	}

	if cmdType == system.DownloadJobType || cmdType == system.PrepareDistUpgradeJobType {
		options["Debug::NoLocking"] = "1"
		// 下载失败多为网络抖动等瞬态问题,交给apt内部重试(重试期间job状态不变,不会频繁跳变);
		// 安装/升级等会执行dpkg的命令不加该参数
		options["Acquire::Retries"] = strconv.Itoa(downloadRetries)
		args = append(args, "-m")
	}
	// apt-get dist-upgrade 默认不会自动清理无用的旧内核（apt 命令才会），
	// 显式开启仅清理内核的选项，避免与 apt 命令的 dist-upgrade 行为不一致。
	// 只在内核包被标记为 auto 时才生效，不触发其他软件包的 autoremove。
	if cmdType == system.DistUpgradeJobType {
		options["APT::Get::AutomaticRemove::Kernels"] = "true"
	}

	for k, v := range options {
		args = append(args, "-o", k+"="+v)
	}
	switch cmdType {
	case system.InstallJobType:
		args = append(args, "-c", system.LastoreAptV2CommonConfPath)
		args = append(args, "install")
		args = append(args, cmdArgs...)
	case system.PrepareDistUpgradeJobType:
		args = append(args, "-c", system.LastoreAptV2CommonConfPath)
		args = append(args, "dist-upgrade", "-d", "--allow-change-held-packages")
		args = append(args, cmdArgs...)
	case system.DistUpgradeJobType:
		args = append(args, "-c", system.LastoreAptV2CommonConfPath)
		args = append(args, "--allow-downgrades", "--allow-change-held-packages")
		args = append(args, "dist-upgrade")
		args = append(args, cmdArgs...)
	case system.RemoveJobType:
		args = append(args, "-c", system.LastoreAptV2CommonConfPath)
		args = append(args, "autoremove", "--allow-change-held-packages")
		args = append(args, cmdArgs...)
	case system.DownloadJobType:
		args = append(args, "-c", system.LastoreAptV2CommonConfPath)
		args = append(args, "install", "-d", "--allow-change-held-packages")
		args = append(args, cmdArgs...)
	case system.UpdateSourceJobType:
		args = append(args, cmdArgs...)
		args = append(args, "-o", "APT::Status-Fd=3", "update", "--fix-missing", "--allow-releaseinfo-change")
		return exec.Command(AptGetBinPath, args...)
	case system.CleanJobType:
		return exec.Command(LastoreAptCleanBinPath)
	case system.BackupJobType:
		return exec.Command(DeepinImmutableCtlPath, "admin", "deploy", "--backup", "-j", "-w")
	case system.IncrementalDownloadJobType:
		args := []string{"upgrade", "--download-only", "--status-fd", "3"}
		args = append(args, cmdArgs...)
		return exec.Command(DeepinImmutableCtlPath, args...)
	case system.IncrementalUpdateJobType:
		args := []string{"upgrade", "--status-fd", "3"}
		args = append(args, cmdArgs...)
		return exec.Command(DeepinImmutableCtlPath, args...)
	case system.FixErrorJobType:
		var errType system.JobErrorType
		if len(cmdArgs) >= 1 {
			errType = system.JobErrorType(cmdArgs[0])
		}
		// FixError 需要加上apt参数项
		var aptOption []string
		var aptOptionString string
		if len(cmdArgs) > 1 {
			aptOption = cmdArgs[1:]
			aptOptionString = strings.Join(aptOption, " ")
		}
		switch errType {
		case system.ErrorDpkgInterrupted:
			return exec.Command(AptGetBinPath, "-y", "-c", system.LastoreAptV2CommonConfPath, "-f", "install", aptOptionString) // #nosec G204
		case system.ErrorDependenciesBroken:
			args = append(args, "-c", system.LastoreAptV2CommonConfPath)
			args = append(args, "-f", "install")
			args = append(args, aptOption...)
		default:
			panic("invalid error type " + errType)
		}
	}

	return exec.Command("apt-get", args...)
}

func newAPTCommand(cmdSet system.CommandSet, jobId string, cmdType string, fn system.Indicator, deliveryFn system.DeliveryIndicator, cmdArgs []string) *system.Command {
	cmd := createCommandLine(cmdType, cmdArgs)

	// See aptCommand.Abort
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r := &system.Command{
		JobId:                     jobId,
		CmdSet:                    cmdSet,
		Indicator:                 fn,
		DeliveryIndicator:         deliveryFn,
		ParseJobError:             parseJobError,
		ParseProgressInfo:         parseProgressInfo,
		ParseDeliveryDownloadInfo: parseDeliveryDownloadInfo,
		Cmd:                       cmd,
		Cancelable:                true,
	}
	cmd.Stdout = &r.Stdout

	cmdSet.AddCMD(r)
	return r
}

func parseJobError(stdErrStr string, stdOutStr string) *system.JobError {
	switch {
	case strings.Contains(stdErrStr, "Failed to fetch"):
		if strings.Contains(stdErrStr, "rename failed, Operation not permitted") {
			return &system.JobError{
				ErrType:   system.ErrorOperationNotPermitted,
				ErrDetail: stdErrStr,
			}
		}
		if strings.Contains(stdErrStr, "No space left on device") {
			return &system.JobError{
				ErrType:   system.ErrorInsufficientSpace,
				ErrDetail: stdErrStr,
			}
		}
		return &system.JobError{
			ErrType:   system.ErrorFetchFailed,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "Sub-process /usr/bin/dpkg returned an error code"),
		strings.Contains(stdErrStr, "Sub-process /usr/bin/dpkg received a segmentation fault."),
		strings.Contains(stdErrStr, "Sub-process /usr/bin/dpkg exited unexpectedly"):
		idx := strings.Index(stdOutStr, "\ndpkg:")
		var detail string
		if idx == -1 {
			detail = stdOutStr
		} else {
			detail = stdOutStr[idx+1:]
		}
		// Include stderr to provide more context for dpkg errors
		if stdErrStr != "" {
			detail = fmt.Sprintf("stderr: %s\ndetail: %s", stdErrStr, detail)
		}

		return &system.JobError{
			ErrType:   system.ErrorDpkgError,
			ErrDetail: detail,
		}

	case strings.Contains(stdErrStr, "Unable to locate package"):
		return &system.JobError{
			ErrType:   system.ErrorPkgNotFound,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "Unable to correct problems,"+
		" you have held broken packages"):

		idx := strings.Index(stdOutStr,
			"The following packages have unmet dependencies:")
		var detail string
		if idx == -1 {
			detail = stdOutStr
		} else {
			detail = stdOutStr[idx:]
		}
		return &system.JobError{
			ErrType:   system.ErrorUnmetDependencies,
			ErrDetail: detail,
		}

	case strings.Contains(stdErrStr, "has no installation candidate"):
		return &system.JobError{
			ErrType:   system.ErrorNoInstallationCandidate,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "You don't have enough free space") || strings.Contains(stdErrStr, "No space left on device"):
		return &system.JobError{
			ErrType:   system.ErrorInsufficientSpace,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "There were unauthenticated packages"):
		return &system.JobError{
			ErrType:   system.ErrorUnauthenticatedPackages,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "I/O error"):
		return &system.JobError{
			ErrType:   system.ErrorIO,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "don't have permission to access"):
		return &system.JobError{
			ErrType:   system.ErrorOperationNotPermitted,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "dpkg: error processing") && strings.Contains(stdErrStr, "--unpack"):
		return &system.JobError{
			ErrType:   system.ErrorDamagePackage,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "Hash Sum mismatch"):
		return &system.JobError{
			ErrType:   system.ErrorDamagePackage,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "Corrupted file"):
		return &system.JobError{
			ErrType:   system.ErrorDamagePackage,
			ErrDetail: stdErrStr,
		}

	case strings.Contains(stdErrStr, "The list of sources could not be read"):
		detail := stdErrStr
		return &system.JobError{
			ErrType:   system.ErrorInvalidSourcesList,
			ErrDetail: detail,
		}

	default:
		return &system.JobError{
			ErrType:   system.ErrorUnknown,
			ErrDetail: stdErrStr,
		}
	}
}

func DownloadPackages(packages []string, environ map[string]string, options map[string]string) (string, error) {
	var args = []string{}
	for k, v := range options {
		args = append(args, "-o", k+"="+v)
	}

	args = append(args, "-c", system.LastoreAptV2CommonConfPath)
	args = append(args, "download")
	args = append(args, packages...)
	logger.Debug("download package with args:", args)
	cmd := exec.Command("apt-get", args...)
	// 下载目录放在 root 独占目录：/tmp 全局可写，可预测路径会被本地用户预置
	if err := utils.EnsureRuntimeDir(); err != nil {
		return "", err
	}
	tmpPath, err := os.MkdirTemp(utils.RuntimeDirPath, "apt-download-")
	if err != nil {
		return "", err
	}
	cmd.Dir = tmpPath
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err = cmd.Run()
	if err != nil {
		_ = os.RemoveAll(tmpPath)
		return "", parseJobError(errBuf.String(), "")
	}
	return tmpPath, nil
}

// DeepinImmutableCtlPath 为 deepin-immutable-ctl 二进制路径,提取为变量以便测试注入假 bin。
var DeepinImmutableCtlPath = system.DeepinImmutableCtlPath

// 以下二进制路径提取为变量以便测试注入假 bin。
var (
	AptGetBinPath          = "/usr/bin/apt-get"
	LastoreAptCleanBinPath = "/usr/bin/lastore-apt-clean"
	DpkgBinPath            = "/usr/bin/dpkg"
)

// In incremental update mode, returns true if all packages are cached, otherwise returns false.
func IsIncrementalUpdateCached(sourceArgs string) bool {
	cmd := exec.Command(DeepinImmutableCtlPath, "upgrade", "check")
	if sourceArgs != "" {
		cmd.Env = append(os.Environ(), "DEEPIN_IMMUTABLE_UPGRADE_APT_OPTION="+sourceArgs)
	}
	// Need download count: xxx
	output, err := cmd.Output()
	if err == nil {
		matchFlag := "Need download count: "
		lines := strings.Split(string(output), "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			index := strings.Index(line, matchFlag)
			if index >= 0 {
				count, err := strconv.Atoi(strings.TrimSpace(line[index+len(matchFlag):]))
				if err == nil {
					if count == 0 {
						return true
					}
				}
			}
		}
	}
	return false
}
