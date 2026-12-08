import json
import sys

from package_guard_policy import POLICY_DIRECTORY, load_package_lists, read_protection_enabled


def warn(path, reason):
    print(f"{path}: {reason}", file=sys.stderr)


if __name__ == "__main__":
    phase, = sys.argv[1:]
    if phase not in ("before", "after"):
        sys.exit("expected before or after")
    enabled = read_protection_enabled(warn)
    packages = sorted(load_package_lists(POLICY_DIRECTORY, warn)) if enabled and phase == "before" else []
    print(json.dumps({"enabled": enabled, "packages": packages}))
