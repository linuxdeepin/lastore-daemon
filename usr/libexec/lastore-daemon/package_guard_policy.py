import base64
import binascii
import gettext
import os
from pathlib import Path
import re
import stat
import struct
import subprocess
import sys


POLICY_DIRECTORY = Path("/etc/deepin/package-guard/protected-packages.d")
EXIT_PROTECTED_PACKAGE = 42
PACKAGE_NAME = re.compile(r"[a-z0-9][a-z0-9+.-]+", re.ASCII)
DCONFIG_KEY = "package-guard-enabled"
DCONFIG_RESOURCE = "org.deepin.dde.lastore"
DCONFIG_TIMEOUT = 60

LOCALE_DIRECTORY = "/usr/share/locale"


def print_refusal(blocked, details=()):
    locale = next((os.environ[name] for name in
                   ("DEEPIN_LASTORE_LANG", "LC_ALL", "LC_MESSAGES", "LANG")
                   if os.environ.get(name)), "en_US")
    locale = locale.split("@", 1)[0].split(".", 1)[0]
    translations = gettext.NullTranslations()
    if locale in {"zh_CN", "zh_HK", "zh_TW"}:
        try:
            translations = gettext.translation("lastore-daemon", LOCALE_DIRECTORY, [locale], fallback=True)
        except (OSError, ValueError, LookupError, struct.error):
            pass

    package_list = ", ".join(sorted(blocked)).replace("\r", r"\r").replace("\n", r"\n")

    def _(message):
        translated = translations.gettext(message)
        if re.fullmatch(r"[^%]*%s[^%]*", translated) and len(translated.splitlines()) == 1:
            return translated % package_list
        return message % package_list

    # xgettext: python-format
    text = _("Error: Protected packages, removal blocked: %s")
    print(text, file=sys.stderr)
    for detail in details:
        print(detail, file=sys.stderr)


def read_protection_enabled(warn):
    try:
        result = subprocess.run(
            ["/usr/bin/dde-dconfig", "get", "-a", DCONFIG_RESOURCE, "-r", DCONFIG_RESOURCE,
             "-k", DCONFIG_KEY], capture_output=True, check=True, timeout=DCONFIG_TIMEOUT,
        )
        output = result.stdout.strip()
        if output in (b"true", b"false"):
            return output == b"true"
        value = output[:100].decode("utf-8", errors="backslashreplace")
        reason = f"expected true or false, got {value!r}"
    except (OSError, subprocess.SubprocessError) as error:
        reason = str(error)
    warn(f"DConfig {DCONFIG_KEY}", f"{reason}; protection skipped for this invocation")
    return None


def protection_enabled(warn):
    return read_protection_enabled(warn) is True


def read_package_list(path, warn):
    with open(path, "rb") as stream:
        encoded = b"".join(stream.read().split())
    try:
        decoded = base64.b64decode(encoded, validate=True)
    except binascii.Error as error:
        raise ValueError(f"invalid Base64: {error}") from error
    return parse_package_list(decoded.decode("utf-8"), path, warn)


def parse_package_list(text, path, warn):
    packages = set()
    for number, line in enumerate(text.split("\n"), 1):
        package = line.strip()
        if not package or package.startswith("#"):
            continue
        if PACKAGE_NAME.fullmatch(package) is None:
            warn(path, f"ignoring invalid package name on line {number}: {package!r}")
            continue
        packages.add(package)
    return packages


def iter_package_lists(directory, warn):
    directory = Path(directory)

    try:
        if not stat.S_ISDIR(directory.lstat().st_mode):
            warn(directory, "not a directory")
            return
        candidates = sorted(directory.iterdir())
    except OSError as error:
        warn(directory, error)
        return

    for path in candidates:
        if path.suffix != ".list":
            continue
        try:
            if stat.S_ISREG(path.lstat().st_mode):
                yield path, read_package_list(path, warn)
        except (OSError, ValueError) as error:
            warn(path, error)


def load_package_lists(directory, warn):
    packages = set()
    for _, entries in iter_package_lists(directory, warn):
        packages.update(entries)
    return packages


def load_package_sources(directory, warn):
    sources = {}
    for path, entries in iter_package_lists(directory, warn):
        for package in entries:
            sources.setdefault(package, []).append(str(path))
    return sources
