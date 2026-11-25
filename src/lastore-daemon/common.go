// SPDX-FileCopyrightText: 2018 - 2022 UnionTech Software Technology Co., Ltd.
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	utils2 "github.com/linuxdeepin/go-lib/utils"
	"github.com/linuxdeepin/lastore-daemon/src/internal/config"
	"github.com/linuxdeepin/lastore-daemon/src/internal/system"
	"github.com/linuxdeepin/lastore-daemon/src/internal/system/apt"
	"github.com/linuxdeepin/lastore-daemon/src/internal/utils"

	"github.com/godbus/dbus/v5"
	"github.com/linuxdeepin/go-lib/procfs"
)

var _urlReg = regexp.MustCompile(`^[ ]*deb .*((?:https?|ftp|file|p2p|delivery)://[^ ]+)`)

const lastoreGatherInfo = "lastoreGatherInfo"

// allowedProxyKeys 代理环境变量白名单，防止 Session Agent 注入恶意环境变量（如 LD_PRELOAD）导致提权
var allowedProxyKeys = map[string]bool{
	"http_proxy":  true,
	"https_proxy": true,
	"ftp_proxy":   true,
	"no_proxy":    true,
	"all_proxy":   true,
	"HTTP_PROXY":  true,
	"HTTPS_PROXY": true,
	"FTP_PROXY":   true,
	"NO_PROXY":    true,
	"ALL_PROXY":   true,
}

// 获取list文件或list.d文件夹中所有list文件的未被屏蔽的仓库地址
func getUpgradeUrls(path string) []string {
	var upgradeUrls []string
	info, err := os.Stat(path)
	if err != nil {
		logger.Warning(err)
		return nil
	}
	if info.IsDir() {
		infos, err := os.ReadDir(path)
		if err != nil {
			logger.Warning(err)
			return nil
		}
		for _, info := range infos {
			upgradeUrls = append(upgradeUrls, getUpgradeUrls(filepath.Join(path, info.Name()))...)
		}
	} else {
		f, err := os.Open(path)
		if err != nil {
			logger.Warning(err)
			return nil
		}
		defer func(f *os.File) {
			err := f.Close()
			if err != nil {
				logger.Warning(err)
			}
		}(f)
		r := bufio.NewReader(f)
		for {
			s, err := r.ReadString('\n')
			allMatchedString := _urlReg.FindAllStringSubmatch(s, -1)
			for _, MatchedString := range allMatchedString {
				if len(MatchedString) == 2 {
					upgradeUrls = append(upgradeUrls, MatchedString[1])
				}
			}
			if err != nil {
				break
			}
		}
	}
	return upgradeUrls
}

var pkgNameRegexp = regexp.MustCompile(`^[a-z0-9]`)

func NormalizePackageNames(s string) ([]string, error) {
	pkgNames := strings.Fields(s)
	for _, pkgName := range pkgNames {
		if !pkgNameRegexp.MatchString(pkgName) {
			return nil, fmt.Errorf("invalid package name %q", pkgName)
		}
	}

	if s == "" || len(pkgNames) == 0 {
		return nil, fmt.Errorf("empty value")
	}
	return pkgNames, nil
}

// makeEnvironWithSender 从sender获取 DISPLAY XAUTHORITY DEEPIN_LASTORE_LANG环境变量,从manager的agent获取系统代理(手动)的环境变量
func makeEnvironWithSender(m *Manager, sender dbus.Sender) (map[string]string, error) {
	environ := make(map[string]string)
	var err error
	agent := m.userAgents.getActiveLastoreAgent()
	if agent != nil {
		proxyEnviron, err := agent.GetManualProxy(0)
		if err != nil {
			logger.Warning(err)
		} else {
			// 只保留白名单中的代理环境变量，防止注入 LD_PRELOAD 等恶意变量导致提权
			for key, value := range proxyEnviron {
				if allowedProxyKeys[key] {
					environ[key] = value
				}
			}
		}
	}
	pid, err := m.service.GetConnPID(string(sender))
	if err != nil {
		return nil, err
	}
	uid, err := m.service.GetConnUID(string(sender))
	if err != nil {
		return nil, err
	}
	p := procfs.Process(pid)
	envVars, err := p.Environ()
	if err != nil {
		logger.Warningf("failed to get process %d environ: %v", p, err)
	} else {
		environ["DISPLAY"] = envVars.Get("DISPLAY")
		environ["XAUTHORITY"] = envVars.Get("XAUTHORITY")
		environ["DEEPIN_LASTORE_LANG"] = getLang(envVars)
		environ["PACKAGEKIT_CALLER_UID"] = fmt.Sprint(uid)
	}
	return environ, nil
}

func getUsedLang(environ map[string]string) string {
	return environ["DEEPIN_LASTORE_LANG"]
}

func getLang(envVars procfs.EnvVars) string {
	for _, name := range []string{"LC_ALL", "LC_MESSAGE", "LANG"} {
		value := envVars.Get(name)
		if value != "" {
			return value
		}
	}
	return ""
}

func listPackageDesktopFiles(pkg string) []string {
	var result []string
	filenames := system.ListPackageFile(pkg)
	for _, filename := range filenames {
		if strings.HasPrefix(filename, "/usr/") {
			// len /usr/ is 5
			if strings.HasSuffix(filename, ".desktop") &&
				(strings.HasPrefix(filename[5:], "share/applications") ||
					strings.HasPrefix(filename[5:], "local/share/applications")) {

				fileInfo, err := os.Stat(filename)
				if err != nil {
					continue
				}
				if fileInfo.IsDir() {
					continue
				}
				if !utf8.ValidString(filename) {
					continue
				}
				result = append(result, filename)
			}
		}
	}
	return result
}

func getArchiveInfo() (string, error) {
	out, err := exec.Command(apt.LastoreAptCleanBinPath, "-print-json").Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func getNeedCleanCacheSize() (float64, error) {
	output, err := exec.Command(apt.LastoreAptCleanBinPath, "-print-json").Output()
	if err != nil {
		return 0, err
	}
	var archivesInfo map[string]json.RawMessage
	err = json.Unmarshal(output, &archivesInfo)
	if err != nil {
		return 0, err
	}
	size, err := strconv.ParseFloat(string(archivesInfo["total"]), 64)
	if err != nil {
		return 0, err
	}
	return size, nil
}

var _securityConfigUpdateMu sync.Mutex

// 在控制中心打开仅安全更新时,在apt配置文件中增加参数,用户使用命令行安装更新时,也同样仅会进行安全更新
func updateSecurityConfigFile(create bool) error {
	_securityConfigUpdateMu.Lock()
	defer _securityConfigUpdateMu.Unlock()
	configPath := path.Join(aptConfDir, securityConfFileName)
	if create {
		_, err := os.Stat(configPath)
		if err == nil {
			return nil
		}
		configContent := []string{
			`Dir::Etc::SourceParts "/dev/null";`,
			fmt.Sprintf(`Dir::Etc::SourceList "/etc/apt/sources.list.d/%v";`, system.SecurityList),
		}
		config := strings.Join(configContent, "\n")
		err = os.WriteFile(configPath, []byte(config), 0644)
		if err != nil {
			return err
		}
	} else {
		err := os.RemoveAll(configPath)
		if err != nil {
			return err
		}
	}
	return nil
}

const autoDownloadTimeLayout = "15:04"

var _minDelayTime = 10 * time.Second

func parseAutoDownloadTime(hourMinute string, now time.Time) (time.Time, error) {
	if hourMinute == "" {
		return time.Time{}, fmt.Errorf("hourMinute cannot be empty")
	}

	t, err := time.Parse(autoDownloadTimeLayout, hourMinute)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to parse time %q: %w",
			hourMinute, err)
	}

	result := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
	return result, nil
}

func parseAutoDownloadRange(idleDownloadConfig idleDownloadConfig, now time.Time) (TimeRange, error) {
	if idleDownloadConfig.BeginTime == "" || idleDownloadConfig.EndTime == "" {
		return TimeRange{}, fmt.Errorf("begin time and end time cannot be empty")
	}

	beginTime, err := parseAutoDownloadTime(idleDownloadConfig.BeginTime, now)
	if err != nil {
		return TimeRange{}, fmt.Errorf("failed to parse begin time: %w", err)
	}
	endTime, err := parseAutoDownloadTime(idleDownloadConfig.EndTime, now)
	if err != nil {
		return TimeRange{}, fmt.Errorf("failed to parse end time: %w", err)
	}
	// If beginTime is greater than endTime, for example, if beginTime is 23:00 and endTime is 03:00,
	// we need to add one day to endTime to ensure that beginTime is less than endTime.
	if beginTime.After(endTime) {
		endTime = endTime.AddDate(0, 0, 1)
	}
	return NewTimeRange(beginTime, endTime), nil
}

// 根据类型过滤数据
func getFilterPackages(infosMap map[string][]string, updateType system.UpdateType) []string {
	var r []string
	for _, t := range system.AllInstallUpdateType() {
		if updateType&t != 0 {
			info, ok := infosMap[t.JobType()]
			if ok {
				r = append(r, info...)
			}
		}
	}
	return r
}

// aptGetBin is injectable so tests can redirect apt-get invocations without
// touching the real apt cache or triggering a password prompt.
var aptGetBin = "apt-get"

func cleanAllCache() {
	err := exec.Command(aptGetBin, "clean", "-c", system.LastoreAptV2CommonConfPath).Run()
	if err != nil {
		logger.Warning(err)
	}
}

// source.list协议使用了delivery后，需要适用Acquire::delivery::Dl-Limit来进行限速，但是delivery有回退到http协议的机制，
// 所以为了避免回退后限速失效，我们需要同时设置Acquire::http::Dl-Limit和Acquire::delivery::Dl-Limit
const aptHttpLimitKey = "Acquire::http::Dl-Limit"
const aptDeliveryLimitKey = "Acquire::delivery::Dl-Limit"

const upgradeRecordPath = "/var/cache/lastore/upgrade_record.json"

type recordInfo struct {
	UUID            string
	UpgradeTime     string
	UpgradeMode     system.UpdateType
	OriginChangelog interface{}
}

// mode 只能为单一类型
func recordUpgradeLog(uuid string, mode system.UpdateType, originChangelog interface{}, path string) {
	var allContent []recordInfo
	content, _ := os.ReadFile(path)
	if len(content) > 0 {
		err := json.Unmarshal(content, &allContent)
		if err != nil {
			logger.Warning(err)
			return
		}
	}

	info := recordInfo{
		UUID:            uuid,
		UpgradeTime:     time.Now().Format("2006-01-02"),
		UpgradeMode:     mode,
		OriginChangelog: originChangelog,
	}
	allContent = append([]recordInfo{
		info,
	}, allContent...)

	res, err := json.Marshal(allContent)
	if err != nil {
		logger.Warning("failed to marshal all upgrade log:", err)
		return
	}
	err = os.WriteFile(path, res, 0644)
	if err != nil {
		logger.Warning(err)
		return
	}
}

func getHistoryChangelog(path string) (changeLogs string) {
	content, err := os.ReadFile(path)
	if err != nil {
		logger.Warning(err)
		return
	}
	return string(content)
}

func checkSupportDpkgScriptIgnore() bool {
	output, err := exec.Command("dpkg", "--script-ignore-error", "--audit").Output()
	if err != nil {
		logger.Warning("audit dpkg script ignore capability:", err, string(output))
		return false
	}
	return true
}

const (
	coreListPath    = "/usr/share/core-list/corelist"
	coreListPkgName = "deepin-package-list"
)

// coreListVarPath is injectable so tests can redirect the core-list cache read
// without touching the real /var/lib/lastore state.
var coreListVarPath = "/var/lib/lastore/corelist"

// containsPathTraversal 检查 dpkg-deb -c 输出中是否存在路径穿越
// dpkg-deb -c 输出格式: perms owner/group size date time path
func containsPathTraversal(dpkgOutput string) bool {
	lines := strings.Split(dpkgOutput, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// 提取路径：最后一个空格分隔的字段
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		entryPath := fields[len(fields)-1]

		// 检查绝对路径
		if path.IsAbs(entryPath) {
			logger.Warningf("deb contains absolute path: %s", entryPath)
			return true
		}

		// 检查路径穿越：清理后以 ../ 开头或包含 ../
		cleaned := path.Clean(entryPath)
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			logger.Warningf("deb contains path traversal: %s (cleaned: %s)", entryPath, cleaned)
			return true
		}
	}
	return false
}

// debExtractRootPath 需要执行包内脚本的解压根目录。提取为变量以便测试注入临时目录。
// 不能使用 /run/lastore: /run 以 noexec 挂载(见 systemd 默认还有 noexec 的 tmpfs),
// 解压出的脚本会因无执行权限而失败("Permission denied"),这里放在持久状态目录下。
var debExtractRootPath = "/var/lib/lastore/package.d"

// downloadAndExtractDeb 从系统更新仓库下载指定 deb 包并解压到 extractRoot 下的临时目录,
// 返回解压目录。调用方负责删除返回的目录。
// extractRoot 必须位于可执行挂载点,否则包内脚本无法执行。
func downloadAndExtractDeb(pkgName, extractRoot string) (string, error) {
	systemSource := system.GetCategorySourceMap()[system.SystemUpdate]
	var options map[string]string
	if info, err := os.Stat(systemSource); err == nil {
		if info.IsDir() {
			options = map[string]string{
				"Dir::Etc::SourceList":  "/dev/null",
				"Dir::Etc::SourceParts": systemSource,
			}
		} else {
			options = map[string]string{
				"Dir::Etc::SourceList":  systemSource,
				"Dir::Etc::SourceParts": "/dev/null",
			}
		}
	}
	downloadPkg, err := apt.DownloadPackages([]string{pkgName}, nil, options)
	if err != nil {
		return "", fmt.Errorf("download %v failed: %w", pkgName, err)
	}
	// apt 下载的 deb 只用于取出包内文件，解压后即可清理
	defer os.RemoveAll(downloadPkg)
	// 去下载路径查找
	files, err := os.ReadDir(downloadPkg)
	if err != nil {
		return "", err
	}
	var debFile string
	for _, file := range files {
		name := file.Name()

		if strings.HasPrefix(name, pkgName+"_") && strings.HasSuffix(name, ".deb") {
			debFile = filepath.Join(downloadPkg, name)
			break
		}
	}
	if debFile == "" {
		return "", fmt.Errorf("%v deb not found", pkgName)
	}
	return extractDebPackage(debFile, pkgName, extractRoot)
}

// extractDebPackage 校验并解压 deb 包到 extractRoot 下的临时目录,返回解压目录。
// 调用方负责删除返回的目录。
func extractDebPackage(debFile, pkgName, extractRoot string) (string, error) {
	// 解压前检查包内容，防止路径穿越
	checkCmd := exec.Command("dpkg-deb", "-c", debFile) // #nosec G204
	checkOutput, err := checkCmd.Output()
	if err != nil {
		return "", fmt.Errorf("failed to inspect deb contents: %v", err)
	}
	if containsPathTraversal(string(checkOutput)) {
		return "", fmt.Errorf("deb package %s contains path traversal entries", debFile)
	}

	if err := utils.EnsureSecureDir(extractRoot); err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp(extractRoot, pkgName+".XXXXXX")
	if err != nil {
		return "", err
	}
	cmd := exec.Command("dpkg-deb", "-x", debFile, tmpDir) // #nosec G204
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err = cmd.Run()
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	return tmpDir, nil
}

// 下载并解压coreList
// coreList 只读取包内 json 文件、不执行脚本,可以继续放在 noexec 的 /run 下。
func downloadAndDecompressCoreList() (string, error) {
	extractDir, err := downloadAndExtractDeb(coreListPkgName, utils.RuntimeDirPath)
	if err != nil {
		// 下载失败则直接去本地目录查找
		logger.Warningf("download %v failed:%v", coreListPkgName, err)
		return coreListPath, nil
	}
	return filepath.Join(extractDir, coreListPath), nil
}

func getCoreListFromCache() []string {
	// 初始化时获取coreList数据
	data, err := os.ReadFile(coreListVarPath)
	if err != nil {
		logger.Warning(err)
		return nil
	}
	var pkgList PackageList
	err = json.Unmarshal(data, &pkgList)
	if err != nil {
		logger.Warning(err)
		return nil
	}
	var pkgs []string
	for _, pkg := range pkgList.PkgList {
		pkgs = append(pkgs, pkg.PkgName)
	}
	return pkgs
}

type Package struct {
	PkgName string `json:"PkgName"`
	Version string `json:"Version"`
}

type PackageList struct {
	PkgList []Package `json:"PkgList"`
	Version string    `json:"Version"`
}

func getCoreListOnline() []string {
	// 1. download coreList to /var/cache/lastore/archives/
	// 2. 使用dpkg-deb解压deb得到coreList文件
	coreFilePath, err := downloadAndDecompressCoreList()
	if err != nil {
		logger.Warning(err)
		return nil
	}
	// 将coreList 备份到/var/lib/lastore/中
	err = utils2.CopyFile(coreFilePath, coreListVarPath)
	if err != nil {
		logger.Warning("backup coreList failed:", err)
	}
	// 3. 解析文件获取coreList必装列表
	data, err := os.ReadFile(coreFilePath)
	if err != nil {
		logger.Warning(err)
		return nil
	}
	var pkgList PackageList
	err = json.Unmarshal(data, &pkgList)
	if err != nil {
		logger.Warning(err)
		return nil
	}
	var pkgs []string
	for _, pkg := range pkgList.PkgList {
		pkgs = append(pkgs, pkg.PkgName)
	}
	return pkgs
}

const (
	polkitActionUserAdministration     = "com.deepin.lastore.user-administration"
	polkitActionChangeUpgradeDelivery  = "com.deepin.lastore.doUpgradeDelivery"
	polkitActionEnableUpgradeDelivery  = "com.deepin.lastore.enableUpgradeDelivery"
	polkitActionDisableUpgradeDelivery = "com.deepin.lastore.disableUpgradeDelivery"
)

type UpdateSourceConfig map[config.RepoType]*RepoInfo
type RepoInfo struct {
	/*
		UOS_DEFAULT 对应当前dconfig配置；RepoConfig 只读；
		OEM_DEFAULT 对应增加的OEM配置(为配置文件)，使用conf.d机制获取，取最高优先级配置；RepoConfig 只读；
		CUSTOM 默认为空，对应外部调用工具修改的配置，存储在dconfig中,生成的source.list文件存放在/var/lib/lastore/Custom.list.d下；RepoConfig 可读写
	*/
	RepoShowNameZh string
	RepoShowNameEn string
	IsUsing        bool
	RepoConfig     []string // "deb http://ftp.cn.debian.org/debian sid main"
}

func InitConfig(sourceConfig UpdateSourceConfig, oemRepoConfig config.OemRepoConfig, customRepo []string) {
	sourceConfig[config.OSDefaultRepo] = &RepoInfo{}
	sourceConfig[config.OemDefaultRepo] = &RepoInfo{
		RepoShowNameZh: oemRepoConfig.RepoShowNameZh,
		RepoShowNameEn: oemRepoConfig.RepoShowNameEn,
		RepoConfig:     oemRepoConfig.RepoUrl,
	}
	sourceConfig[config.CustomRepo] = &RepoInfo{
		RepoConfig: customRepo,
	}
}

func SetUsingRepoType(sourceConfig UpdateSourceConfig, repoType config.RepoType) {
	for k, v := range sourceConfig {
		if k == repoType {
			v.IsUsing = true
		} else {
			v.IsUsing = false
		}
	}
}

// getFileSha256 calculates the SHA-256 hash of a file.
func getFileSha256(filePath string) (string, error) {
	if filePath == "" {
		return "", fmt.Errorf("filePath cannot be empty")
	}
	hash := sha256.New()
	file, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to open file %q: %w", filePath, err)
	}
	defer file.Close()
	_, err = io.Copy(hash, file)
	if err != nil {
		return "", fmt.Errorf("failed to copy file %q: %w", filePath, err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// getContentSha256 calculates the SHA-256 hash of a string.
func formatSize(bytes float64) string {
	const (
		KB = 1024.0
		MB = KB * 1024
		GB = MB * 1024
		TB = GB * 1024
	)
	cap := uint64(bytes)
	switch {
	case cap < 1024:
		return fmt.Sprintf("%dB", cap)
	case cap < 1024*1024:
		return fmt.Sprintf("%.2fKB", bytes/KB)
	case cap < 1024*1024*1024:
		return fmt.Sprintf("%.2fMB", bytes/MB)
	case cap < 1024*1024*1024*1024:
		return fmt.Sprintf("%.2fGB", bytes/GB)
	default:
		return fmt.Sprintf("%.2fTB", bytes/TB)
	}
}

func getContentSha256(content string) string {
	hash := sha256.New()
	hash.Write([]byte(content))
	return hex.EncodeToString(hash.Sum(nil))
}

// TimeRange represents a time range
type TimeRange struct {
	Start time.Time
	End   time.Time
}

// NewTimeRange creates a new time range
// If start > end, they will be swapped automatically
func NewTimeRange(start, end time.Time) TimeRange {
	if start.After(end) {
		start, end = end, start
	}
	return TimeRange{Start: start, End: end}
}

// Contains determines if a given time point is within the range (inclusive)
func (tr TimeRange) Contains(t time.Time) bool {
	return !t.Before(tr.Start) && !t.After(tr.End)
}

func (tr TimeRange) String() string {
	return fmt.Sprintf("%v ~ %v", tr.Start.Format(time.RFC3339), tr.End.Format(time.RFC3339))
}
