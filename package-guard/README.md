# Package guard

This package installs APT and dpkg hooks that protect selected package names
from removal and replacement operations.

The hooks read regular `*.list` files in `/etc/deepin/package-guard/protected-packages.d/`
without recursing or following symlinks. Each file is Base64-encoded UTF-8 with
one package name per line; blank lines and full-line `#` comments are allowed
after decoding. Entries are merged and deduplicated with no file precedence.
Manage these files as root; Base64 is not a security measure.

The on/off switch is the DConfig boolean
`package-guard-enabled` (default: `true`). Run these commands as root, the
same identity used by the package managers:

```sh
sudo dde-dconfig get -a org.deepin.dde.lastore -r org.deepin.dde.lastore -k package-guard-enabled
sudo dde-dconfig set -a org.deepin.dde.lastore -r org.deepin.dde.lastore -k package-guard-enabled -v true
sudo dde-dconfig set -a org.deepin.dde.lastore -r org.deepin.dde.lastore -k package-guard-enabled -v false
```

Only a successful query returning `true` enables protection. A successful
query returning `false` disables it silently. The hooks share a 60-second
timeout per DConfig query. A failed query (including an unavailable CLI or a
timeout) or an invalid value emits a warning and skips protection for that
invocation. The package depends on `dde-dconfig-daemon` for the configuration CLI.

APT invokes `/usr/libexec/lastore-daemon/guard` without arguments through
`/etc/apt/apt.conf.d/80deepin-package-guard`. Lastore loads the same file
after clearing the pre-install hooks in `apt_v2_common.conf`. The dpkg
registration in `/etc/dpkg/dpkg.cfg.d/deepin-package-guard` invokes the same
entry point with `-d`.

Both hooks reload the policy when checking an operation. When protection is
enabled, an unreadable directory emits a warning. An unreadable or malformed
file emits a warning and is skipped without discarding other entries. If no
valid entries remain, the operation proceeds without protection.
Invalid package-name lines are skipped individually; the remaining entries
still apply. For explicit dpkg `--remove` and `--purge` targets, a failed status
query or malformed query output triggers a warning and falls back to matching
the requested package names against the protection list. The fallback ignores
architecture qualifiers and may block a protected name whose requested instance
is absent. Other check failures emit a warning and let the operation proceed
if the guard has found no match. A match returns exit status `42` internally.
The shared entry point warns and lets the operation proceed on any other
unexpected nonzero status.

For dpkg install and unpack operations, including those initiated by APT, the guard checks `Conflicts`
against both the real names of protected installed packages and the virtual
names listed in their `Provides` fields. Versioned virtual conflicts match the
provided version, not the provider package's own version. The rejection
message lists the names of the protected packages matched by the guard.

For install and unpack operations, including those initiated by APT, the dpkg
guard also rejects `Replaces` matching the real name, version, and architecture
of an installed protected package. It does not match virtual names or block
same-package, same-architecture upgrades on this basis. This check is
conservative: it blocks the matching relation without inspecting file overlap,
so legitimate partial file migrations can also be blocked.

The guard accepts `-E` (`--skip-same-version`) but still checks every archive.
A conflict with a protected package blocks the entire command even if dpkg
would have skipped that archive. If the guard allows the command, dpkg
decides which archives to skip.

Maintain the built-in list as UTF-8 plain text in `package-guard/default.list`.
`make install` encodes it as Base64 in the staging tree; the Debian package ships
only the encoded `default.list` in the policy directory. To add packages on a
target system, place another Base64-encoded `*.list` in that directory.

## Upgrade, removal, and recovery

The old `guard.conf` is no longer shipped or read. Upgrading does not migrate
or proactively delete it. If it previously disabled protection, set the new
DConfig key to `false` to keep protection disabled.

On upgrade, dpkg updates unmodified registrations. If you customized either
registration, merge your changes into the new version, keeping the `-x` checks,
the exit-status handling, and APT's version 2 protocol settings. Keeping the old bare-path registrations
can still block package operations after removal.

Ordinary removal leaves the registration and policy conffiles in place, but
each registration skips its hook when it is no longer executable. Reinstalling
restores the executables and reactivates protection. Purging removes the conffiles.

If an older version has already been removed and the leftover registrations
block package operations, move them out of their configuration directories
before reinstalling. The old registrations can fail before the fixed package's
maintainer scripts run. From a root shell, set `deb` to the path of the fixed
`.deb` from a verified source. Omit the corresponding `mv` if only one old
registration remains:

```sh
backup=$(mktemp -d /root/lastore-guard-recovery.XXXXXX) || exit 1
mv -- /etc/apt/apt.conf.d/80deepin-package-guard "$backup/" || exit 1
mv -- /etc/dpkg/dpkg.cfg.d/deepin-package-guard "$backup/" || exit 1
dpkg --force-confmiss -i "$deb"
```

Check that both new registrations are present after reinstalling. Do not copy
the old registrations back wholesale or move the protection lists.

## Audit and tests

On a representative target installation, audit the checked-in list without
modifying any packages:

```sh
python3 package-guard/audit-removal.py > removal-audit.tsv
python3 package-guard/audit-removal.py remmina remmina-plugin-rdp
```

Each row simulates removing one package without autoremove and lists the
other packages APT would remove. `--list` selects a single Base64 policy file
instead of the repository's plain-text source list.
Terminal output colors each column for dark backgrounds; redirected output is
plain TSV. Set `NO_COLOR` or use a non-interactive stdout to disable colors.
Uninstalled packages are not tested. If a removal would also remove a package
that remains listed, the APT hook would still block that transaction. This is
not a guarantee for other package versions, dependency alternatives, or direct
dpkg operations, and the audit does not evaluate runtime feature impact.
Before unlisting a metapackage, separately simulate removing it with
`apt-get -s --autoremove remove` on the target image: packages installed as
automatic dependencies may become eligible for cleanup.

Run the isolated regression suite with:

```sh
make package-guard-test
```
