// SPDX-FileCopyrightText: 2018 - 2022 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/godbus/dbus/v5"
	agent "github.com/linuxdeepin/go-dbus-factory/session/org.deepin.dde.lastore1.agent"
	login1 "github.com/linuxdeepin/go-dbus-factory/system/org.freedesktop.login1"
	"github.com/linuxdeepin/go-lib/dbusutil"
	"github.com/linuxdeepin/go-lib/gettext"
	"github.com/linuxdeepin/go-lib/procfs"
	"github.com/linuxdeepin/lastore-daemon/src/internal/config"
	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/linuxdeepin/lastore-daemon/src/internal/system/apt"
	"github.com/linuxdeepin/lastore-daemon/src/internal/utils"
)

/*
NOTE: Most of export function of Manager will hold the lock,
so don't invoke they in inner functions
*/

func (m *Manager) CleanArchives(sender dbus.Sender) (job dbus.ObjectPath, busErr *dbus.Error) {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return "/", dbusutil.ToError(err)
	}
	jobObj, err := m.cleanArchives(false)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}
	return jobObj.getPath(), nil
}

func (m *Manager) CleanJob(sender dbus.Sender, jobId string) *dbus.Error {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return dbusutil.ToError(err)
	}
	return dbusutil.ToError(m.cleanJob(jobId))
}

func (m *Manager) FixError(sender dbus.Sender, errType string) (job dbus.ObjectPath, busErr *dbus.Error) {
	m.service.DelayAutoQuit()

	// root、特殊 uid 和 allow-caller 白名单直通，其余调用方走 polkit。
	err := m.checkInvokePermission(sender)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}

	jobObj, err := m.delFixError(sender, errType)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}
	return jobObj.getPath(), nil
}

func (m *Manager) GetArchivesInfo(sender dbus.Sender) (info string, busErr *dbus.Error) {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return "", dbusutil.ToError(err)
	}
	info, err := getArchiveInfo()
	if err != nil {
		return "", dbusutil.ToError(err)
	}
	return info, nil
}

func (m *Manager) HandleSystemEvent(sender dbus.Sender, eventType string) *dbus.Error {
	return dbusutil.ToError(m.delHandleSystemEvent(sender, eventType))
}

func (m *Manager) InstallPackage(sender dbus.Sender, jobName string, packages string) (job dbus.ObjectPath,
	busErr *dbus.Error) {
	m.service.DelayAutoQuit()

	// root、特殊 uid 和 allow-caller 白名单直通，其余调用方走 polkit。
	err := m.checkInvokePermission(sender)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}

	jobObj, err := m.installPackage(sender, jobName, packages)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}
	return jobObj.getPath(), nil
}

func (m *Manager) InstallPackageFromRepo(sender dbus.Sender, jobName string, sourceListPath string, repoListPath string, cachePath string, packageName []string) (jobPath dbus.ObjectPath,
	busErr *dbus.Error) {
	logger.Infof("enter InstallPackageFromRepo,jobName:%v, sourceListPath:%v, repoListPath:%v, cachePath:%v", jobName, sourceListPath, repoListPath, cachePath)

	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return "/", dbusutil.ToError(err)
	}

	jobObj, err := m.delInstallPackageFromRepo(sender, jobName, sourceListPath, repoListPath, cachePath, packageName)
	if err != nil {
		logger.Error(err)
		return "/", dbusutil.ToError(err)
	}

	return jobObj.getPath(), nil
}

func (m *Manager) PackageExists(sender dbus.Sender, pkgId string) (exist bool, busErr *dbus.Error) {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return false, dbusutil.ToError(err)
	}
	return system.QueryPackageInstalled(pkgId), nil
}

func (m *Manager) PackageInstallable(sender dbus.Sender, pkgId string) (installable bool, busErr *dbus.Error) {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return false, dbusutil.ToError(err)
	}
	return system.QueryPackageInstallable(pkgId), nil
}

func (m *Manager) GetUpdateLogs(sender dbus.Sender, updateType system.UpdateType) (changeLogs string, busErr *dbus.Error) {
	if err := m.checkInvokePermission(sender); err != nil {
		return "", dbusutil.ToError(err)
	}
	res := make(map[system.UpdateType]interface{})
	if updateType&system.SystemUpdate != 0 {
		res[system.SystemUpdate] = m.updatePlatform.SystemUpdateLogs
	}

	if updateType&system.SecurityUpdate != 0 {
		res[system.SecurityUpdate] = m.updatePlatform.GetCVEUpdateLogs(m.updater.getUpdatablePackagesByType(system.SecurityUpdate))
	}

	if len(res) == 0 {
		return "", dbusutil.ToError(fmt.Errorf("%s", "Unknown update type"))
	}

	logs, err := json.Marshal(res)
	if err != nil {
		return "", dbusutil.ToError(err)
	}

	return string(logs), nil
}

// GetHistoryLogs changeLogs json解析后数据结构
// type recordInfo struct {
//	UUID        string
//	UpgradeTime string
//	UpgradeMode system.UpdateType
//	ChangelogEn []string
//	ChangelogZh []string
// }

func (m *Manager) GetHistoryLogs(sender dbus.Sender) (changeLogs string, busErr *dbus.Error) {
	if err := m.checkInvokePermission(sender); err != nil {
		return "", dbusutil.ToError(err)
	}
	return getHistoryChangelog(upgradeRecordPath), nil
}

func (m *Manager) PackagesSize(sender dbus.Sender, packages []string) (int64, *dbus.Error) {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return 0, dbusutil.ToError(err)
	}
	m.ensureUpdateSourceOnce()
	var err error
	var allPackageSize float64
	m.PropsMu.RLock()
	mode := m.UpdateMode
	m.PropsMu.RUnlock()
	if packages == nil || len(packages) == 0 { // 如果传的参数为空,则根据updateMode获取所有需要下载包的大小
		_, allPackageSize, err = system.QuerySourceDownloadSize(mode, nil)
		if err != nil {
			logger.Warning(err)
		}
	} else {
		// 查询包(可能不止一个)的大小,即使当前开启的仓库没有包含该包,依旧返回该包的大小
		_, allPackageSize, err = system.QueryPackageDownloadSize(system.AllInstallUpdate, packages...)
	}
	if err != nil || allPackageSize == system.SizeUnknown {
		logger.Warningf("PackagesDownloadSize(%q)=%0.2f %v\n", strings.Join(packages, " "), allPackageSize, err)
	}

	return int64(allPackageSize), dbusutil.ToError(err)
}

func (m *Manager) PackagesDownloadSize(sender dbus.Sender, packages []string) (int64, *dbus.Error) {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return 0, dbusutil.ToError(err)
	}
	m.ensureUpdateSourceOnce()
	var err error
	var size float64
	m.PropsMu.RLock()
	mode := m.UpdateMode
	m.PropsMu.RUnlock()
	if packages == nil || len(packages) == 0 { // 如果传的参数为空,则根据updateMode获取所有需要下载包的大小
		size, _, err = system.QuerySourceDownloadSize(mode, nil)
		if err != nil {
			logger.Warning(err)
		}
	} else {
		// 查询包(可能不止一个)需要下载的大小,如果当前打开的仓库没有该包,则返回0
		size, _, err = system.QueryPackageDownloadSize(mode, packages...)
	}
	if err != nil || size == system.SizeUnknown {
		logger.Warningf("PackagesDownloadSize(%q)=%0.2f %v\n", strings.Join(packages, " "), size, err)
	}

	if m.config.UseIncrementalUpdate() && size > 0 && apt.IsIncrementalUpdateCached("") {
		size = 0.0
	}

	return int64(size), dbusutil.ToError(err)
}

func (m *Manager) PauseJob(sender dbus.Sender, jobId string) *dbus.Error {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return dbusutil.ToError(err)
	}
	m.do.Lock()
	err := m.jobManager.PauseJob(jobId)
	m.do.Unlock()

	if err != nil {
		logger.Warningf("PauseJob %q error: %v\n", jobId, err)
	}
	return dbusutil.ToError(err)
}

func (m *Manager) RegisterAgent(sender dbus.Sender, path dbus.ObjectPath) *dbus.Error {
	logger.Infof("Register lastore agent form %v, sender:%v.", path, sender)
	// root、特殊 uid 和 allow-caller 白名单直通，其余调用方走 polkit。
	if err := m.checkInvokePermission(sender); err != nil {
		return dbusutil.ToError(err)
	}
	uid, err := m.service.GetConnUID(string(sender))
	if err != nil {
		logger.Warning(err)
		return dbusutil.ToError(err)
	}
	uidStr := strconv.Itoa(int(uid))
	m.userAgents.addUser(uidStr)

	sessionDetails, err := m.loginManager.ListSessions(0)
	if err != nil {
		logger.Warning(err)
		return dbusutil.ToError(err)
	}
	sysBus := m.service.Conn()
	// 更新LANG
	pid, err := m.service.GetConnPID(string(sender))
	if err != nil {
		logger.Warning(err)
		return dbusutil.ToError(err)
	}

	proc := procfs.Process(pid)
	envVars, err := proc.Environ()
	logger.Infof(" agent envVars: %+v", getLang(envVars))
	if err != nil {
		logger.Warningf("failed to get process %d environ: %v", proc, err)
	} else {
		m.userAgents.addLang(uidStr, getLang(envVars))
		gettext.SetLocale(gettext.LcAll, m.userAgents.getActiveLastoreAgentLang())
	}

	for _, detail := range sessionDetails {
		if detail.UID == uid {
			session, err := login1.NewSession(sysBus, detail.Path)
			if err != nil {
				logger.Warning(err)
				continue
			}
			newlyAdded := m.userAgents.addSession(uidStr, session)
			if newlyAdded {
				m.watchSession(uidStr, session)
			}
		}
	}

	a, err := agent.NewAgent(m.service.Conn(), string(sender), path)
	if err != nil {
		logger.Warning(err)
		return dbusutil.ToError(err)
	}
	m.userAgents.addAgent(uidStr, a)
	m.saveLastoreCache()
	return nil
}

func (m *Manager) RemovePackage(sender dbus.Sender, jobName string, packages string) (job dbus.ObjectPath,
	busErr *dbus.Error) {
	m.service.DelayAutoQuit()

	// root、特殊 uid 和 allow-caller 白名单直通，其余调用方走 polkit。
	err := m.checkInvokePermission(sender)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}

	jobObj, err := m.removePackage(sender, jobName, packages)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}
	return jobObj.getPath(), nil
}

func (m *Manager) SetAutoClean(sender dbus.Sender, enable bool) *dbus.Error {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return dbusutil.ToError(err)
	}
	if m.AutoClean == enable {
		return nil
	}

	// save the config to disk
	err := m.config.SetAutoClean(enable)
	if err != nil {
		return dbusutil.ToError(err)
	}

	m.AutoClean = enable
	err = m.emitPropChangedAutoClean(enable)
	if err != nil {
		logger.Warning(err)
	}
	return nil
}

func (m *Manager) StartJob(sender dbus.Sender, jobId string) *dbus.Error {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return dbusutil.ToError(err)
	}
	m.do.Lock()
	err := m.jobManager.MarkStart(jobId)
	m.do.Unlock()

	if err != nil {
		logger.Warningf("StartJob %q error: %v\n", jobId, err)
		return dbusutil.ToError(err)
	}
	return nil
}

func (m *Manager) UnRegisterAgent(sender dbus.Sender, path dbus.ObjectPath) *dbus.Error {
	// root、特殊 uid 和 allow-caller 白名单直通，其余调用方走 polkit。
	if err := m.checkInvokePermission(sender); err != nil {
		return dbusutil.ToError(err)
	}
	uid, err := m.service.GetConnUID(string(sender))
	if err != nil {
		logger.Warning(err)
		return dbusutil.ToError(err)
	}

	err = m.userAgents.removeAgent(strconv.Itoa(int(uid)), path)
	if err != nil {
		logger.Warning(err)
		return dbusutil.ToError(err)
	}
	logger.Debugf("agent unregistered, sender: %q, agentPath: %q", sender, path)
	return nil
}

func (m *Manager) UpdateSource(sender dbus.Sender) (job dbus.ObjectPath, busErr *dbus.Error) {
	m.service.DelayAutoQuit()

	err := m.checkInvokePermission(sender)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}

	jobObj, err := m.updateSource(sender)
	if err != nil {
		logger.Warning(err)
		return "/", dbusutil.ToError(err)
	}

	return jobObj.getPath(), nil
}

func (m *Manager) DistUpgradePartly(sender dbus.Sender, mode system.UpdateType, needBackup bool) (job dbus.ObjectPath, busErr *dbus.Error) {
	m.service.DelayAutoQuit()

	// root、特殊 uid 和 allow-caller 白名单直通，其余调用方走 polkit。
	err := m.checkInvokePermission(sender)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}

	return m.distUpgradePartly(sender, mode, needBackup)
}

// PrepareFullScreenUpgrade option json -> struct
//
//	type fullUpgradeOption struct {
//		DoUpgrade         bool
//		DoUpgradeMode     system.UpdateType
//		IsPowerOff        bool
//		PreGreeterCheck   bool
//		AfterGreeterCheck bool
//	}
func (m *Manager) PrepareFullScreenUpgrade(sender dbus.Sender, option string) *dbus.Error {
	supportOption := len(strings.TrimSpace(option)) > 0

	// 锁屏前端可能经 deepin-security-loader 启动，先按 trusted sender 放行，其余调用方再走 polkit。
	// root、特殊 uid 和 allow-caller 白名单直通，其余调用方走 polkit。
	err := m.checkInvokePermission(sender)
	if err != nil {
		return dbusutil.ToError(err)
	}
	logger.Infof("start PrepareFullScreenUpgrade with option: %s", option)

	if supportOption {
		opt := fullUpgradeOption{}
		err = json.Unmarshal([]byte(option), &opt)
		if err != nil {
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		// 在线更新时填充部分属性
		opt.DoUpgrade = true
		opt.PreGreeterCheck = false
		opt.AfterGreeterCheck = false
		opt.MajorUpgrade = m.isMajorUpgradeForMode(opt.DoUpgradeMode)
		content, err := json.Marshal(opt)
		if err != nil {
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		tmpFile, err := os.CreateTemp("/tmp", "deepin_update_option_*.json")
		if err != nil {
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		tmpPath := tmpFile.Name()
		if _, err := tmpFile.Write(content); err != nil {
			_ = os.Remove(tmpPath)
			tmpFile.Close()
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		tmpFile.Close()

		if err := os.Chmod(tmpPath, 0644); err != nil {
			_ = os.Remove(tmpPath)
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		if err := os.Rename(tmpPath, optionFilePathTemp); err != nil {
			_ = os.Remove(tmpPath)
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
	}

	terminate := func() error {
		pid, err := m.service.GetConnPID(string(sender))
		if err != nil {
			logger.Warning(err)
			return err
		}
		sessionPath, err := m.getLoginSessionPath(sender, pid)
		if err != nil {
			logger.Warning(err)
			return err
		}
		session, err := login1.NewSession(m.service.Conn(), sessionPath)
		if err != nil {
			logger.Warning(err)
			return err
		}
		seatPath, err := session.Seat().Get(0)
		if err != nil {
			logger.Warning(err)
			return err
		}
		seat, err := login1.NewSeat(m.service.Conn(), seatPath.Path)
		if err != nil {
			logger.Warning(err)
			return err
		}
		err = seat.Terminate(0)
		if err != nil {
			logger.Warning(err)
			return err
		} else {
			logger.Info("terminate seat")
			return nil
		}
	}
	err = terminate()
	if err != nil {
		// 如果上述方法出错，需要采用重启lightdm方案，此时所有图形session也都会退出
		_, err = m.systemd.RestartUnit(0, "display-manager.service", "replace")
		if err != nil {
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		logger.Info("RestartUnit display-manager")
	}
	return nil
}

// getLoginSessionPath resolves the logind session for the D-Bus caller.
// Callers such as dde-lock run as systemd user services outside a logind
// session, so fall back to matching a seat session by caller UID before
// letting PrepareFullScreenUpgrade restart display-manager.service.
func (m *Manager) getLoginSessionPath(sender dbus.Sender, pid uint32) (dbus.ObjectPath, error) {
	sessionPath, err := m.loginManager.GetSessionByPID(0, pid)
	if err == nil {
		return sessionPath, nil
	}
	logger.Warningf("GetSessionByPID for pid %d failed: %v, try finding session by uid", pid, err)
	uid, uidErr := m.service.GetConnUID(string(sender))
	if uidErr != nil {
		logger.Warning(uidErr)
		return "", err
	}
	fallbackPath, findErr := findLoginSessionByUID(m.loginManager, uid)
	if findErr != nil {
		logger.Warning(findErr)
		return "", err
	}
	return fallbackPath, nil
}

func findLoginSessionByUID(manager login1.Manager, uid uint32) (dbus.ObjectPath, error) {
	sessions, err := manager.ListSessions(0)
	if err != nil {
		return "", err
	}
	for _, detail := range sessions {
		if detail.UID == uid && detail.SeatId != "" {
			logger.Infof("found login session %s (seat %s) for uid %d", detail.SessionId, detail.SeatId, uid)
			return detail.Path, nil
		}
	}
	return "", fmt.Errorf("no login session with seat found for uid %d", uid)
}

func (m *Manager) QueryAllSizeWithSource(sender dbus.Sender, mode system.UpdateType) (int64, *dbus.Error) {
	if err := m.checkInvokePermission(sender); err != nil {
		return 0, dbusutil.ToError(err)
	}
	var sourcePathList []string
	for _, t := range system.AllInstallUpdateType() {
		category := mode & t
		if category != 0 {
			sourcePath := system.GetCategorySourceMap()[category]
			sourcePathList = append(sourcePathList, sourcePath)
		}
	}
	var pkgList []string
	if mode&system.SystemUpdate != 0 {
		pkgList = m.coreList
	}
	_, allSize, err := system.QuerySourceDownloadSize(mode, pkgList)
	if err != nil || allSize == system.SizeUnknown {
		logger.Warningf("failed to get %v source size:%v", strings.Join(sourcePathList, " and "), err)
	} else {
		logger.Infof("%v size is:%s", strings.Join(sourcePathList, " and "), formatSize(float64(allSize)))
	}

	return int64(allSize), dbusutil.ToError(err)
}

func (m *Manager) PrepareDistUpgradePartly(sender dbus.Sender, mode system.UpdateType) (job dbus.ObjectPath, busErr *dbus.Error) {
	m.service.DelayAutoQuit()

	// root、特殊 uid 和 allow-caller 白名单直通，其余调用方走 polkit。
	err := m.checkInvokePermission(sender)
	if err != nil {
		return "/", dbusutil.ToError(err)
	}

	jobObj, err := m.prepareDistUpgrade(sender, mode, initiatorUser)
	if err != nil {
		logger.Warning(err)
		return "/", dbusutil.ToError(err)
	}
	return jobObj.getPath(), nil
}

func (m *Manager) CheckUpgrade(sender dbus.Sender, checkMode system.UpdateType, checkOrder uint32) (job dbus.ObjectPath, busErr *dbus.Error) {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return "", dbusutil.ToError(err)
	}
	job, err := m.checkUpgrade(sender, checkMode, checkType(checkOrder))
	if err != nil {
		logger.Warning(err)
		return "", dbusutil.ToError(err)
	}
	logger.Info("CheckUpgrade jobPath:", job)
	return job, nil
}

func (m *Manager) PowerOff(sender dbus.Sender, reboot bool) *dbus.Error {
	if err := m.checkInvokePermission(sender); err != nil {
		return dbusutil.ToError(err)
	}
	target := "poweroff.target"
	if reboot {
		target = "reboot.target"
	}
	// Submit the shutdown job directly to PID 1 to bypass logind's inhibitor
	// check for this authorized request (PMS #264871). Normal service shutdown
	// lets Xorg exit and release its DRM handles before i915 shuts down.
	_, err := m.systemd.StartUnit(0, target, "replace-irreversibly")
	if err != nil {
		logger.Warningf("failed to start %s: %v", target, err)
		return dbusutil.ToError(err)
	}
	return nil
}

// SetUpdateSources 设置系统、安全更新的仓库
func (m *Manager) SetUpdateSources(sender dbus.Sender, updateType system.UpdateType, repoType config.RepoType, repoConfig []string, isReset bool) *dbus.Error {
	// 管理员鉴权
	err := m.checkInvokePermission(sender)
	if err != nil {
		return dbusutil.ToError(err)
	}

	// 修改仓库后，重置可安装状态
	err = m.config.UpdateLastoreDaemonStatus(config.CanUpgrade, false)
	if err != nil {
		logger.Warning(err)
	}
	// 判断设置的源类型
	if !repoType.IsValid() {
		return dbusutil.ToError(fmt.Errorf("invalid repo type: %v", repoType))
	}
	if repoType == config.CustomRepo {
		if len(repoConfig) == 0 {
			logger.Warning("custom repo config is invalid")
			return dbusutil.ToError(errors.New("custom repo config is invalid"))
		}
		// 使用apt-get check 检查仓库是否合规。
		// 临时 sources.list 放在 root 独占目录：/tmp 全局可写，固定/可预测路径可被本地用户预置。
		if err := utils.EnsureRuntimeDir(); err != nil {
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		tmpFile, err := os.CreateTemp(utils.RuntimeDirPath, "custom_repo_*.list")
		if err != nil {
			logger.Warning(err)
		} else {
			tmpList := tmpFile.Name()
			defer os.Remove(tmpList)
			_, err = tmpFile.Write([]byte(strings.Join(repoConfig, "\n")))
			tmpFile.Close()
			if err != nil {
				logger.Warning(err)
			} else {
				o, err := exec.Command("/usr/bin/apt-get", "check", "-o", "Debug::NoLocking=1",
					"-o", fmt.Sprintf("Dir::Etc::sourcelist=%v", tmpList), "-o", "Dir::Etc::SourceParts=/dev/null").CombinedOutput()
				if err != nil {
					logger.Warning("apt-get check error", string(o))
					return dbusutil.ToError(fmt.Errorf("repo format error:%v", string(o)))
				}
			}
		}
	}
	// 判断是系统或安全仓库，分别设置配置
	switch updateType {
	case system.SystemUpdate:
		err := m.config.SetSystemRepoType(repoType)
		if err != nil {
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		if repoType == config.CustomRepo {
			if isReset {
				err = m.config.SetSystemCustomSource(repoConfig)
			} else {
				err = m.config.SetSystemCustomSource(append(m.config.SystemCustomSource, repoConfig...))
			}
			if err != nil {
				logger.Warning(err)
				return dbusutil.ToError(err)
			}
		}
	case system.SecurityUpdate:
		err := m.config.SetSecurityRepoType(repoType)
		if err != nil {
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
		m.config.SecurityRepoType = repoType
		if repoType == config.CustomRepo {
			if isReset {
				err = m.config.SetSecurityCustomSource(repoConfig)
			} else {
				err = m.config.SetSecurityCustomSource(append(m.config.SecurityCustomSource, repoConfig...))
			}
			if err != nil {
				logger.Warning(err)
				return dbusutil.ToError(err)
			}
		}
	default:
		return dbusutil.ToError(fmt.Errorf("not supported update type: %v to set source", updateType))
	}
	m.reloadOemConfig(false)
	return nil
}

func (m *Manager) ConfirmRollback(sender dbus.Sender, confirm bool) *dbus.Error {
	err := m.checkInvokePermission(sender)
	if err != nil {
		return dbusutil.ToError(err)
	}

	if confirm {
		needReboot := m.immutableManager.osTreeNeedRebootAfterRollback()
		err = m.immutableManager.osTreeRollback()
		if err != nil {
			logger.Warning(err)
		}

		if needReboot {
			err := m.PowerOff(sender, true)
			if err != nil {
				logger.Warning(err)
			}
		}
	} else {
		return m.PowerOff(sender, true)
	}
	return nil
}

func (m *Manager) CanRollback(sender dbus.Sender) (bool, string, *dbus.Error) {
	if err := m.checkInvokePermission(sender); err != nil {
		return false, "", dbusutil.ToError(err)
	}
	can, info := m.immutableManager.osTreeCanRollback()
	return can, info, nil
}

func (m *Manager) GetUpdateDetails(sender dbus.Sender, fd dbus.UnixFD, realTime bool) (busErr *dbus.Error) {
	m.service.DelayAutoQuit()
	if err := m.checkInvokePermission(sender); err != nil {
		return dbusutil.ToError(err)
	}
	f := os.NewFile(uintptr(fd), "")
	if realTime {
		m.logFdsMu.Lock()
		m.logFds = append(m.logFds, f)
		m.logFdsMu.Unlock()
	} else {
		defer f.Close()
		// 使用流式复制，避免将整个文件读入内存
		logFile, err := os.Open(logTmpPath)
		if err != nil {
			logger.Warningf("failed to open file: %v", err)
			return dbusutil.ToError(err)
		}
		defer logFile.Close()

		_, err = io.Copy(f, logFile)
		if err != nil {
			logger.Warning(err)
			return dbusutil.ToError(err)
		}
	}
	return nil
}

func (m *Manager) SetAllowCaller(uniqueName string) *dbus.Error {
	logger.Infof("try to add allow caller unique name: %q", uniqueName)
	err := m.addAllowCaller(uniqueName)
	logger.Infof("current allow caller list is :%+v", m.allowCallServiceList)
	if err != nil {
		logger.Warning(err)
		return dbusutil.ToError(err)
	}
	logger.Infof("all allow sender is :%+v", m.allowCallServiceList)
	return nil
}
