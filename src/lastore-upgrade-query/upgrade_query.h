#pragma once

#include <vector>
#include <string>
#include <cstdint>

class UpgradePackage
{
public:
    std::string Name;
    std::string InstalledVersion;
    std::string CandidateVersion;
    std::string Architecture;
    std::string Codename;
    std::string Component;
    std::string Site;
    std::string Filename;
    uint64_t Size = 0;
    uint64_t InstalledSize = 0;
    std::string Hash;
    std::string Uri;

    bool Valid(std::string &reason) const;
};

// GetUpgradePackages 计算本次需要下载与安装的包。
//
// extra_packages 是不在依赖关系内的额外包（由 lastore-daemon 按环境条件筛选）：
// apt 的升级计算不会选中它们，只有显式标记才会出现在最终列表里。无法定位、没有
// 候选版本或本地已安装的包名直接忽略，不影响其余包。
std::vector<UpgradePackage> GetUpgradePackages(const std::string &sourcelist,
                                               const std::string &sourceparts,
                                               bool allow_downgrades = false,
                                               const std::vector<std::string> &extra_packages = {});
