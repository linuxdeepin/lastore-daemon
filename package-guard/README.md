# Package guard

This package installs APT and dpkg hooks that protect selected package names
from removal and replacement operations.

The protection list is `/etc/deepin/package-guard/protected-packages.list`,
with one package name per line. The on/off switch is the DConfig boolean
`package-guard-enabled` (default: `true`). Run these commands as root, the
same identity used by the package managers:

```sh
sudo dde-dconfig get -a org.deepin.dde.lastore -r org.deepin.dde.lastore -k package-guard-enabled
sudo dde-dconfig set -a org.deepin.dde.lastore -r org.deepin.dde.lastore -k package-guard-enabled -v true
sudo dde-dconfig set -a org.deepin.dde.lastore -r org.deepin.dde.lastore -k package-guard-enabled -v false
```

Only a successful query returning `true` enables protection. A successful query
returning `false` disables it without a warning. An invalid value or a failed
query (including an unavailable CLI or a 3600-second timeout) warns and skips
protection for that operation, regardless of the schema default.

APT invokes `/usr/libexec/lastore-daemon/apt-package-guard` through
`/etc/apt/apt.conf.d/80deepin-package-guard`. Direct dpkg operations invoke
`/usr/libexec/lastore-daemon/dpkg-package-guard` through
`/etc/dpkg/dpkg.cfg.d/deepin-package-guard`.

Both hooks reload the policy when checking an operation. When protection is
enabled, a missing package list, an I/O error (including permission denied), or
a UTF-8 decoding error emits a warning and skips protection for that operation.
Restore the list from a trusted copy or fix its permissions to restore protection.
Invalid package-name lines are skipped individually; the remaining entries
still apply. Once a valid non-empty policy
is loaded, malformed APT input, dpkg arguments, package metadata, or status
queries are rejected.

Edit the conffile list for the target product.

## Upgrade, removal, and recovery

The old `guard.conf` is no longer shipped or read. Upgrading does not migrate
or proactively delete it. If it previously disabled protection, set the new
DConfig key to `false` to keep protection disabled.

On upgrade, dpkg updates unmodified registrations. If you customized either
registration, merge your changes into the new version, keeping the `-x` checks
and APT's version 2 protocol settings. Keeping the old bare-path registrations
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
the old registrations back wholesale or move `protected-packages.list`.

## Audit and tests

On a representative target installation, audit the checked-in list without
modifying any packages:

```sh
python3 package-guard/audit-removal.py > removal-audit.tsv
python3 package-guard/audit-removal.py remmina remmina-plugin-rdp
```

Each row simulates removing one package without autoremove and lists the
other packages APT would remove. `--list` selects a different policy file.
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
