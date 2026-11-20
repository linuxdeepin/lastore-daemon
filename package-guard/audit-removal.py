import argparse
import os
from pathlib import Path
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "usr/libexec/lastore-daemon"))
from package_guard_policy import parse_package_list, read_package_list

SOURCE_LIST = ROOT / "package-guard/default.list"
ESSENTIAL_REMOVAL_WARNING = "WARNING: The following essential packages will be removed."
BOLD = "\033[1m"
RESET = "\033[0m"
COLUMN_COLORS = ("\033[96m", "\033[92m", "\033[93m", "\033[95m")


def run(*command):
    return subprocess.run(command, check=True, text=True, capture_output=True,
                          env={**os.environ, "LC_ALL": "C"})


def print_row(*values, header=False):
    color = (sys.stdout.isatty() and os.environ.get("TERM") != "dumb"
             and "NO_COLOR" not in os.environ)
    fields = []
    for index, value in enumerate(values):
        field = str(value)
        if color:
            weight = BOLD if header else ""
            field = f"{weight}{COLUMN_COLORS[index]}{field}{RESET}"
        fields.append(field)
    print("\t".join(fields))


def main():
    parser = argparse.ArgumentParser(description="Audit APT removal cascades without changing the system.")
    parser.add_argument("--list", type=Path, help="audit only this Base64 list")
    parser.add_argument("packages", nargs="*", help="packages to audit (default: entire list)")
    args = parser.parse_args()
    def warn(path, reason):
        print(f"{parser.prog}: warning: {path}: {reason}", file=sys.stderr)

    list_path = args.list if args.list is not None else SOURCE_LIST
    try:
        if args.list is None:
            protected = parse_package_list(list_path.read_text(encoding="utf-8"), list_path, warn)
        else:
            protected = read_package_list(args.list, warn)
    except (OSError, ValueError) as error:
        parser.error(f"{list_path}: {error}")
    packages = dict.fromkeys(args.packages or sorted(protected))
    unknown = packages.keys() - protected
    if unknown:
        parser.error("not in protection list: " + ", ".join(sorted(unknown)))

    installed = {}
    metadata_format = "${db:Status-Status}\t${Package}\t${Architecture}\n"
    for line in run("/usr/bin/dpkg-query", "-W", f"-f={metadata_format}").stdout.splitlines():
        status, package, arch = line.split("\t")
        if status == "installed":
            installed.setdefault(package, []).append(f"{package}:{arch}")

    print_row("package", "status", "other-listed-removals", "other-removals", header=True)
    failed = False
    for package in packages:
        variants = installed.get(package)
        if not variants:
            print_row(package, "not-installed", "-", "-")
            continue
        try:
            result = run("/usr/bin/apt-get", "-s", "--no-auto-remove", "remove", *variants)
        except subprocess.CalledProcessError as error:
            detail = " ".join((error.stderr or error.stdout).split())
            print_row(package, f"simulation-error: {detail}", "-", "-")
            failed = True
            continue
        if any(ESSENTIAL_REMOVAL_WARNING in stream for stream in (result.stdout, result.stderr)):
            print_row(package, f"simulation-error: {ESSENTIAL_REMOVAL_WARNING}", "-", "-")
            failed = True
            continue
        removed = {line.split()[1].split(":", 1)[0] for line in result.stdout.splitlines()
                   if line.startswith(("Remv ", "Purg "))}
        if package not in removed:
            print_row(package, "removal-not-confirmed", "-", "-")
            failed = True
            continue
        removed.discard(package)
        listed = ",".join(sorted(removed & protected)) or "-"
        other = ",".join(sorted(removed - protected)) or "-"
        print_row(package, "simulated", listed, other)
    return int(failed)


if __name__ == "__main__":
    raise SystemExit(main())
