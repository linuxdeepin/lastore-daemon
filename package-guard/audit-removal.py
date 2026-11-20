import argparse
import os
from pathlib import Path
import subprocess
import sys


DEFAULT_LIST = (Path(__file__).resolve().parents[1]
                / "etc/deepin/package-guard/protected-packages.list")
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
    parser.add_argument("--list", type=Path, default=DEFAULT_LIST)
    parser.add_argument("packages", nargs="*", help="packages to audit (default: entire list)")
    args = parser.parse_args()
    protected = dict.fromkeys(line.partition("#")[0].strip()
                              for line in args.list.read_text().splitlines())
    protected.pop("", None)
    packages = dict.fromkeys(args.packages or protected)
    if unknown := packages.keys() - protected.keys():
        parser.error("not in protection list: " + ", ".join(sorted(unknown)))

    installed = {}
    metadata_format = "${db:Status-Status}\t${Package}\t${Architecture}\n"
    for line in run("dpkg-query", "-W", f"-f={metadata_format}").stdout.splitlines():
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
            result = run("apt-get", "-s", "--no-auto-remove", "remove", *variants)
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
        listed = ",".join(sorted(removed & protected.keys())) or "-"
        other = ",".join(sorted(removed - protected.keys())) or "-"
        print_row(package, "simulated", listed, other)
    return int(failed)


if __name__ == "__main__":
    raise SystemExit(main())
