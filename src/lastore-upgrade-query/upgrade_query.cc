#include <apt-pkg/init.h>
#include <apt-pkg/cachefile.h>
#include <apt-pkg/pkgcache.h>
#include <apt-pkg/algorithms.h>
#include <apt-pkg/pkgsystem.h>
#include <apt-pkg/progress.h>
#include <apt-pkg/error.h>
#include <apt-pkg/acquire.h>
#include <apt-pkg/upgrade.h>
#include <apt-pkg/depcache.h>
#include <apt-pkg/sourcelist.h>
#include <apt-pkg/indexfile.h>
#include <apt-pkg/policy.h>
#include <apt-pkg/pkgrecords.h>
#include <apt-pkg/hashes.h>

#include <iostream>
#include <vector>
#include <string>
#include <cstring>
#include <cstdlib>

#include "upgrade_query.h"

bool UpgradePackage::Valid(std::string &reason) const
{
    if (Name.empty()) {
        reason = "Name is empty";
        return false;
    }
    if (CandidateVersion.empty()) {
        reason = "CandidateVersion is empty";
        return false;
    }
    if (Architecture.empty()) {
        reason = "Architecture is empty";
        return false;
    }
    if (Filename.empty()) {
        reason = "Filename is empty";
        return false;
    }
    if (Hash.empty()) {
        reason = "Hash is empty";
        return false;
    }

    // Check uint64_t fields - they should not be 0
    if (Size == 0) {
        reason = "Size is 0";
        return false;
    }

    return true;
}

UpgradePackage GetUpgradePackage(pkgCacheFile &Cache, pkgRecords &Recs,
                                 const pkgSourceList *srcList, const pkgCache::PkgIterator &pkg)
{
    UpgradePackage result;
    pkgCache::VerIterator candVer = Cache->GetCandidateVersion(pkg);

    result.Name = pkg.Name();

    // Fill installed version if present
    pkgCache::VerIterator curVer = pkg.CurrentVer();
    if (!curVer.end()) {
        result.InstalledVersion = curVer.VerStr();
    }

    if (!candVer.end()) {
        result.CandidateVersion = candVer.VerStr();
        result.Architecture = candVer.Arch();
        result.Size = candVer->Size;
        result.InstalledSize = candVer->InstalledSize;

        // Get file list to find repository information
        pkgCache::VerFileIterator vf = candVer.FileList();
        if (!vf.end()) {
            result.Codename = vf.File().Codename() ? vf.File().Codename() : "";
            result.Component = vf.File().Component() ? vf.File().Component() : "";

            // Get download information
            pkgCache::PkgFileIterator pf = vf.File();
            if (!pf.end()) {
                result.Site = pf.Site() ? pf.Site() : "";
            }

            // Use pkgRecords to get detailed download information
            pkgRecords::Parser &parser = Recs.Lookup(vf);
            result.Filename = parser.FileName();

            // Construct URI using pkgIndexFile
            if (srcList) {
                pkgIndexFile *index;
                if (srcList->FindIndex(pf, index) && index) {
                    result.Uri = index->ArchiveURI(parser.FileName());
                }
            }

            // Get hash information
            HashStringList hashes = parser.Hashes();
            if (!hashes.empty()) {
                const HashString *hash = hashes.find(NULL);
                if (hash) {
                    result.Hash = hash->toStr();
                }
            }
        }
    }

    return result;
}

// recordExtraPackages 把额外包显式标记为安装。
//
// 额外包不在依赖关系内，apt 的升级计算不会选中它们：即使对应的 deb 已经存在，
// 也不会出现在模拟计划里，安装阶段自然也不会安装。这里逐个标记，让它们进入
// 同一份最终列表。无法定位或没有候选版本的包名只记录到 stderr，不影响其余包。
static void recordExtraPackages(pkgCacheFile &Cache,
                                const std::vector<std::string> &extra_packages)
{
    for (const auto &name : extra_packages)
    {
        pkgCache::GrpIterator grp = Cache->FindGrp(name.c_str());
        if (grp.end())
        {
            std::cerr << "Extra package not found in any source: " << name << std::endl;
            continue;
        }

        pkgCache::PkgIterator pkg = grp.FindPreferredPkg();
        if (pkg.end())
        {
            std::cerr << "No installable architecture for extra package: " << name << std::endl;
            continue;
        }

        pkgCache::VerIterator candVer = Cache->GetCandidateVersion(pkg);
        if (candVer.end())
        {
            std::cerr << "No candidate version for extra package: " << name << std::endl;
            continue;
        }

        // 保留已安装的版本：额外包只在未安装时需要安装。
        if (!pkg.CurrentVer().end())
            continue;

        if (!Cache->MarkInstall(pkg, true))
            std::cerr << "Failed to mark extra package for install: " << name << std::endl;
    }
}

std::vector<UpgradePackage> GetUpgradePackages(const std::string &sourcelist,
                                               const std::string &sourceparts,
                                               bool allow_downgrades,
                                               const std::vector<std::string> &extra_packages)
{
    std::vector<UpgradePackage> result;
    if (!pkgInitConfig(*_config)) {
        std::cerr << "Failed to initialize APT config" << std::endl;
        return result;
    }

    if (!pkgInitSystem(*_config, _system)) {
        std::cerr << "Failed to initialize APT system" << std::endl;
        return result;
    }

    // disable debug output
    _config->CndSet("quiet::NoProgress", true);
    _config->Set("quiet", 1);

    _config->Set("APT::Get::allow-downgrades", allow_downgrades);

    // If custom paths are provided, set configuration items
    if (!sourcelist.empty()) {
        _config->Set("Dir::Etc::sourcelist", sourcelist);
    }
    if (!sourceparts.empty()) {
        _config->Set("Dir::Etc::sourceparts", sourceparts);
    }

    pkgCacheFile Cache;
    OpTextProgress Prog(*_config);
    if (!Cache.Open(&Prog, false)) {
        std::cerr << "Could not open cache" << std::endl;
        return result;
    }

    APT::Upgrade::Upgrade(*Cache, APT::Upgrade::ALLOW_EVERYTHING);
    recordExtraPackages(Cache, extra_packages);
    Cache->MarkAndSweep();

    pkgRecords Recs(Cache);
    pkgSourceList *srcList = Cache.GetSourceList();
    result.reserve(Cache->Head().PackageCount / 4); // Reserve approximate space

    for (pkgCache::PkgIterator pkg = Cache->PkgBegin(); !pkg.end(); ++pkg) {
        const pkgDepCache::StateCache &state = (*Cache)[pkg];

        if (state.NewInstall() || state.Upgrade() || state.Downgrade()) {
            result.emplace_back(GetUpgradePackage(Cache, Recs, srcList, pkg));
        }
    }

    return result;
}
