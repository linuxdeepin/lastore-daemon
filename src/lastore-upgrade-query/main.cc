#include <iostream>
#include <iomanip>
#include <string>
#include <vector>
#include <nlohmann/json.hpp>
#include "upgrade_query.h"

int main(int argc, char **argv)
{
    std::string sourcelist = "";
    std::string sourcepart = "";
    bool outputJson = false;
    bool allowDowngrades = false;
    // 额外包：由调用方（lastore-daemon）按环境条件筛选后传入，这里只负责把它们
    // 并进最终的下载与安装列表，不重新解析基线包。
    std::vector<std::string> extraPackages;

    // Support customizing sourcelist path via command line arguments
    for (int i = 1; i < argc; i++) {
        std::string arg = argv[i];
        if (arg == "--sourcelist" && i + 1 < argc) {
            sourcelist = argv[++i];
        } else if (arg == "--sourceparts" && i + 1 < argc) {
            sourcepart = argv[++i];
        } else if (arg == "-j" || arg == "--json") {
            outputJson = true;
        } else if (arg == "--allow-downgrades") {
            allowDowngrades = true;
        } else if (arg == "--extra-package" && i + 1 < argc) {
            extraPackages.emplace_back(argv[++i]);
        } else if (arg == "--help" || arg == "-h") {
            std::cout << "Usage: " << argv[0] << " [options]\n"
                      << "Options:\n"
                      << "  --sourcelist <file>       Specify custom sources.list file path\n"
                      << "  --sourceparts <dir>       Specify custom sources.list.d directory path\n"
                      << "  -j, --json               Output results in JSON format\n"
                      << "  --allow-downgrades       Allow downgrade installation\n"
                      << "  --extra-package <name>   Mark an extra package for install (repeatable)\n"
                      << "  --help, -h               Show this help message\n";
            return 0;
        }
    }

    std::vector<UpgradePackage> packages =
            GetUpgradePackages(sourcelist, sourcepart, allowDowngrades, extraPackages);

    std::string reason;
    for (const auto &pkgItem : packages) {
        if (!pkgItem.Valid(reason)) {
            std::cerr << "Invalid package: " << pkgItem.Name << " (" << reason << ")" << std::endl;
            return 1;
        }
    }

    if (outputJson) {
        nlohmann::json json_array = nlohmann::json::array();

        for (const auto &pkg : packages) {
            json_array.push_back({ { "name", pkg.Name },
                                   { "installed_version", pkg.InstalledVersion },
                                   { "candidate_version", pkg.CandidateVersion },
                                   { "architecture", pkg.Architecture },
                                   { "codename", pkg.Codename },
                                   { "component", pkg.Component },
                                   { "site", pkg.Site },
                                   { "filename", pkg.Filename },
                                   { "size", pkg.Size },
                                   { "installed_size", pkg.InstalledSize },
                                   { "hash", pkg.Hash },
                                   { "uri", pkg.Uri } });
        }

        std::cout << json_array.dump() << '\n';
    } else {
        std::cout << "\n=== Retrieved Package Information ===\n"
                  << "Total " << packages.size() << " packages found\n";

        for (const auto &pkg : packages) {
            std::cout << "\nname: " << pkg.Name << "\n"
                      << "candidate_version: " << pkg.CandidateVersion << "\n";

            if (!pkg.InstalledVersion.empty()) {
                std::cout << "installed_version: " << pkg.InstalledVersion << "\n";
            }

            std::cout << "architecture: " << pkg.Architecture << "\n"
                      << "codename: " << pkg.Codename << "\n"
                      << "component: " << pkg.Component << "\n"
                      << "site: " << pkg.Site << "\n"
                      << "filename: " << pkg.Filename << "\n"
                      << "size: " << std::fixed << std::setprecision(2)
                      << pkg.Size / 1024.0 / 1024.0 << " MB\n"
                      << "installed_size: " << std::fixed << std::setprecision(2)
                      << pkg.InstalledSize / 1024.0 / 1024.0 << " MB\n"
                      << "hash: " << pkg.Hash << "\n"
                      << "uri: " << pkg.Uri << "\n";
        }
    }

    return 0;
}
