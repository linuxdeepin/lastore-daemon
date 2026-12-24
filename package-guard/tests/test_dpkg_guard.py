"""Guard regression tests, including real dpkg operating only under /tmp."""
import base64
from contextlib import redirect_stderr
import importlib.util
import importlib.machinery
import io
import os
import shlex
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
HOOK = HERE.parents[1] / 'usr' / 'libexec' / 'lastore-daemon' / 'dpkg-package-guard'
sys.path.insert(0, str(HOOK.parent))
loader = importlib.machinery.SourceFileLoader('dpkg_guard', str(HOOK))
spec = importlib.util.spec_from_loader('dpkg_guard', loader)
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)
CORE = 'guard-test-desktop'
VIRTUAL = 'guard-test-session'


class EnglishGuardTest(unittest.TestCase):
    def setUp(self):
        language = patch.dict(os.environ, {'DEEPIN_LASTORE_LANG': 'en_US'})
        language.start()
        self.addCleanup(language.stop)


class GuardTest(EnglishGuardTest):
    def test_arguments(self):
        with patch.dict(os.environ, {'DPKG_ADMINDIR': '/env/db'}):
            self.assertEqual(guard.operation_context(['dpkg', '-iR', '--root=/tmp/root',
                '--admindir', '/tmp/db', '--log', '/tmp/log', '--', 'a b'], True),
                ('/tmp/db', False, True, ['a b']))
            self.assertEqual(guard.removal_context(['dpkg', '-Pa']), ('/env/db', True, []))
            self.assertEqual(guard.operation_context(['dpkg', '--admindir=/tmp/db',
                '--root', '/tmp/root', '--instdir=/other', '-i', 'a.deb'], True)[0],
                '/tmp/root/var/lib/dpkg')
        with self.assertRaises(ValueError):
            guard.operation_context(['dpkg', '-i', '--unknown', 'a.deb'], True)
        with self.assertRaises(ValueError):
            guard.operation_context(['dpkg', '--root'], True)

    def test_skip_same_version_arguments(self):
        for options in (['-iE'], ['-i', '-E'], ['--unpack', '--skip-same-version']):
            with self.subTest(options=options):
                self.assertEqual(guard.operation_context(['dpkg', *options, 'a.deb'], True)[-1],
                                 ['a.deb'])
        self.assertEqual(guard.operation_context(['dpkg', '-i', '--', '-E'], True)[-1], ['-E'])

    def test_removals(self):
        with patch.object(guard, 'pending_removals', return_value={CORE}) as query:
            self.assertEqual(guard.protected_removals('purge', ['dpkg', '-Pa'], {CORE}), {CORE})
            query.assert_called_once()

    def test_pending_removal_matches_survive_later_invalid_record(self):
        match = f'{CORE}\tdeinstall\tinstalled\n'
        for output, expected in ((match + 'malformed\n', guard.EXIT_PROTECTED_PACKAGE),
                                 ('malformed\n' + match, 0)):
            query = subprocess.CompletedProcess(['dpkg-query'], 0, output, '')
            with self.subTest(output=output), patch.dict(os.environ, {'DPKG_HOOK_ACTION': 'remove'}), \
                 patch.object(guard, 'load_protected_packages', return_value={CORE}), \
                 patch.object(guard, 'find_dpkg_argv', return_value=['dpkg', '--remove', '--pending']), \
                 patch.object(guard.subprocess, 'run', return_value=query), \
                 redirect_stderr(io.StringIO()) as error:
                self.assertEqual(guard.main(), expected)
                self.assertIn('cannot check remove:', error.getvalue())
                if expected:
                    self.assertIn('keeping confirmed protection matches', error.getvalue())
                    self.assertIn(CORE, error.getvalue())
                else:
                    self.assertIn('protection skipped for this invocation', error.getvalue())
                    self.assertNotIn('Error: Protected packages, removal blocked:', error.getvalue())

    def test_explicit_removal_states(self):
        installed = f'{CORE}\tamd64\tinstalled\n'
        residual = f'{CORE}\tarm64\tconfig-files\n'
        for action, target, output, blocked in (
                ('remove', CORE + ':arm64', installed + residual, set()),
                ('remove', CORE + ':amd64', installed + residual, {CORE}),
                ('remove', CORE, installed + residual, {CORE}),
                ('remove', CORE, residual * 2, {CORE}),
                ('remove', CORE + ':arm64', residual + f'{CORE}\t\tinstalled\n', {CORE}),
                ('purge', CORE + ':arm64', residual, {CORE}),
                ('remove', CORE + ':i386', installed, set()),
                ('purge', CORE + ':i386', installed, set()),
                ('remove', CORE + ':i386', f'{CORE}\t\tinstalled\n', {CORE}),
                ('remove', CORE + ':', '', {CORE}),
                ('purge', CORE + ':arm64:extra', '', {CORE}),
                ('remove', CORE, '', set()),
                ('purge', CORE, '', set()),
                ('remove', CORE, residual.replace('config-files', 'unpacked'), {CORE}),
                ('remove', CORE, residual.replace('config-files', 'unknown'), {CORE}),
                ('remove', CORE, residual.replace('config-files', 'not-installed'), set()),
                ('purge', CORE, residual.replace('config-files', 'not-installed'), set()),
                ('remove', 'ordinary', '', set())):
            with self.subTest(action=action, target=target, output=output), \
                 patch.object(guard, 'checked_output', return_value=output) as query:
                argv = ['dpkg', '--admindir=/tmp/db', '--' + action, target, 'ordinary']
                self.assertEqual(guard.protected_removals(action, argv, {CORE}), blocked)
                if target == 'ordinary':
                    query.assert_not_called()
                else:
                    query.assert_called_once_with(['/usr/bin/dpkg-query', '--admindir=/tmp/db', '-W',
                        '-f=${Package}\t${Architecture}\t${db:Status-Status}\n'])

    def test_explicit_removal_with_missing_and_installed_targets(self):
        missing = 'guard-test-missing'
        with patch.object(guard, 'checked_output', return_value=f'{CORE}\tamd64\tinstalled\n'):
            self.assertEqual(guard.protected_removals('remove', ['dpkg', '-r', missing, CORE],
                                                      {missing, CORE}), {CORE})

    def test_explicit_removal_query_failure(self):
        for action in ('remove', 'purge'):
            argv = ['dpkg', '--' + action, CORE + ':arm64', 'ordinary']
            for output, error, detail in (
                    ('malformed', None, 'not enough values to unpack'),
                    (None, OSError('cannot execute dpkg-query'), 'cannot execute dpkg-query'),
                    (None, subprocess.CalledProcessError(1, 'dpkg-query'), 'non-zero exit status 1'),
                    (None, subprocess.TimeoutExpired('dpkg-query', 15), 'timed out')):
                with self.subTest(action=action, output=output, error=error), \
                     patch.dict(os.environ, {'DPKG_HOOK_ACTION': action}), \
                     patch.object(guard, 'load_protected_packages', return_value={CORE}), \
                     patch.object(guard, 'find_dpkg_argv', return_value=argv), \
                     patch.object(guard, 'checked_output', return_value=output, side_effect=error), \
                     redirect_stderr(io.StringIO()) as stderr:
                    self.assertEqual(guard.main(), guard.EXIT_PROTECTED_PACKAGE)
                    self.assertIn('warning: cannot query explicit removal targets:', stderr.getvalue())
                    self.assertIn(detail, stderr.getvalue())
                    self.assertIn('falling back to package-name protection', stderr.getvalue())
                    self.assertIn(f'Error: Protected packages, removal blocked: {CORE}',
                                  stderr.getvalue().splitlines())

    def test_metadata_and_failures(self):
        with patch.object(guard, 'checked_output', return_value='Package: example\nArchitecture: all\nConflicts: '+CORE+',\n other\n'):
            self.assertEqual(len(guard.package_relations(guard.control_fields('a')['conflicts'], 'Conflicts')), 2)
        for value in (CORE + ' | other', CORE + ' (invalid)', CORE + ','):
            with self.assertRaises(ValueError):
                guard.package_relations(value, 'Conflicts')
        for action in ('install', 'unpack'):
            with patch.dict(os.environ, {'DPKG_HOOK_ACTION': action}), \
                 patch.object(guard, 'load_protected_packages', return_value={CORE}), \
                 patch.object(guard, 'find_dpkg_argv', return_value=['dpkg', '-i', 'missing.deb']), \
                 patch.object(guard, 'installation_conflicts', side_effect=subprocess.TimeoutExpired('dpkg-query', 15)), \
                 redirect_stderr(io.StringIO()) as error:
                self.assertEqual(guard.main(), 0)
                self.assertIn(f"cannot check {action}: Command 'dpkg-query' timed out after 15 seconds",
                              error.getvalue())

    def test_unavailable_arguments_or_internal_error_allows_operation(self):
        for error in (None, RuntimeError('unexpected guard failure')):
            with self.subTest(error=error), patch.dict(os.environ, {'DPKG_HOOK_ACTION': 'remove'}), \
                 patch.object(guard, 'load_protected_packages', return_value={CORE}), \
                 patch.object(guard, 'find_dpkg_argv', return_value=None, side_effect=error), \
                 redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(guard.main(), 0)
                self.assertIn('warning: cannot check remove:', stderr.getvalue())
                self.assertIn(str(error) if error else 'cannot determine dpkg arguments', stderr.getvalue())

    def test_status_batch(self):
        enumeration = (f'{CORE}\tall\t1.0\tunpacked\n'
                       'guard-peer\tamd64\t2.0\tinstalled\nguard-peer\tarm64\t2.0\tinstalled\n'
                       'guard-removed\tall\t1.0\tconfig-files\n')
        core_status = (f'Package: {CORE}\nArchitecture: all\nVersion: 1.0\nStatus: install ok unpacked\n'
                       f'Provides: {VIRTUAL},\n another-virtual (= 3.0), ignored-virtual (>= 4.0)\n')
        peers = '\n'.join(f'Package: guard-peer\nArchitecture: {architecture}\nVersion: 2.0\n'
                          'Status: install ok installed\n' for architecture in ('amd64', 'arm64'))
        protected = {CORE, 'guard-peer', 'guard-removed', 'guard-missing'}
        with patch.object(guard, 'checked_output', side_effect=[enumeration, core_status + '\n' + peers]) as query:
            self.assertEqual(guard.installed_protected('/tmp/db', protected), [
                (CORE, 'all', '1.0', {VIRTUAL: {None}, 'another-virtual': {'3.0'}}),
                ('guard-peer', 'amd64', '2.0', {}), ('guard-peer', 'arm64', '2.0', {}),
            ])
            self.assertEqual(query.call_count, 2)
            query.assert_called_with(['/usr/bin/dpkg-query', '--admindir=/tmp/db', '-s', '--',
                                      CORE + ':all', 'guard-peer:amd64', 'guard-peer:arm64'])
        with patch.object(guard, 'checked_output', return_value=enumeration) as query:
            self.assertEqual(guard.installed_protected('/tmp/db', {'guard-missing', 'guard-removed'}), [])
            query.assert_called_once()

        for status, reason in ((core_status, 'missing dpkg status'),
                               (core_status + '\n' + core_status, 'duplicate'),
                               (core_status.replace('unpacked', 'installed'), 'changed'),
                               (core_status.replace('Version: 1.0', 'Version: 2.0'), 'changed'),
                               (core_status.replace(VIRTUAL, VIRTUAL + ' | alternative'), f'Provides for {CORE}:all')):
            with self.subTest(reason=reason), \
                 patch.object(guard, 'checked_output', side_effect=[enumeration, status]), \
                 self.assertRaisesRegex(ValueError, reason):
                guard.installed_protected('/tmp/db', protected)
        failure = subprocess.CalledProcessError(1, 'dpkg-query', output=core_status, stderr='query failed')
        with patch.object(guard, 'checked_output', side_effect=[enumeration, failure]), \
             self.assertRaises(subprocess.CalledProcessError):
            guard.installed_protected('/tmp/db', protected)


class RealDpkgTest(EnglishGuardTest):
    def setUp(self):
        super().setUp()
        self.temp = tempfile.TemporaryDirectory(prefix='dpkg-guard-test-')
        self.addCleanup(self.temp.cleanup)
        self.directory = Path(self.temp.name)
        home = self.directory / 'home'
        home.mkdir()
        # --root isolates the package database, but dpkg still reads host hooks.
        self.sandbox = ['bwrap', '--ro-bind', '/', '/', '--dev', '/dev', '--proc', '/proc',
                        '--bind', str(self.directory), str(self.directory),
                        '--tmpfs', '/etc/dpkg', '--setenv', 'HOME', str(home),
                        '--setenv', 'TMPDIR', str(self.directory), '--']
        try:
            subprocess.run(self.sandbox + ['/bin/true'], check=True, capture_output=True, text=True)
        except OSError as error:
            self.skipTest(f'bwrap unavailable: {error}')
        except subprocess.CalledProcessError as error:
            self.skipTest(f'bwrap isolation unavailable: {error.stderr.strip() or error}')
        self.root = self.directory / 'root'
        db = self.root / 'var/lib/dpkg'
        db.mkdir(parents=True)
        (db / 'status').touch()
        self.base = ['dpkg', '--root=' + str(self.root), '--force-not-root',
                     '--force-script-chrootless', '--log=' + str(self.directory / 'dpkg.log')]
        self.install(self.build(CORE))
        self.setting = self.directory / 'dconfig-value'
        self.packages = self.directory / 'default.list'
        self.setting.write_text('true\n')
        self.write_list(self.packages, CORE + '\n')
        wrapper = self.directory / 'hook.py'
        wrapper.write_text(
            'import importlib.machinery\n'
            'import importlib.util\n'
            'from pathlib import Path\n'
            'import subprocess\n'
            'import sys\n'
            f'sys.path.insert(0, {str(HOOK.parent)!r})\n'
            f'loader = importlib.machinery.SourceFileLoader("guard", {str(HOOK)!r})\n'
            'spec = importlib.util.spec_from_loader("guard", loader)\n'
            'guard = importlib.util.module_from_spec(spec)\n'
            'spec.loader.exec_module(guard)\n'
            'real_run = subprocess.run\n'
            'def run(args, **kwargs):\n'
            '    if args[0] == "/usr/bin/dde-dconfig":\n'
            f'        return subprocess.CompletedProcess(args, 0, Path({str(self.setting)!r}).read_bytes(), b"")\n'
            '    return real_run(args, **kwargs)\n'
            'guard.subprocess.run = run\n'
            f'raise SystemExit(guard.main({str(self.directory)!r}))\n')
        self.hook = '--pre-invoke=' + shlex.join(['/usr/bin/python3', str(wrapper)])

    def write_list(self, path, content):
        path.write_bytes(base64.encodebytes(content.encode('utf-8')))

    def test_drop_in_blocks_dpkg_removal(self):
        self.packages.unlink()
        self.write_list(self.packages.with_name('extra.list'), CORE + '\n')
        result = self.run_hook(['--remove', CORE])
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn('Error: Protected packages, removal blocked:', result.stderr)
        self.assertNotIn('dpkg-package-guard: warning:', result.stderr)
        self.assert_core()

    def test_remove_batch_with_missing_protected_instance(self):
        missing = 'guard-test-missing'
        self.write_list(self.packages, f'{CORE}\n{missing}\n')
        ordinary = self.build('ordinary')
        marker = self.root / 'usr/share/ordinary/marker'
        for target in (missing, missing + ':arm64', CORE + ':arm64'):
            with self.subTest(target=target):
                self.install(ordinary)
                result = self.run_hook(['--remove', target, 'ordinary'])
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertNotIn('dpkg-package-guard: warning:', result.stderr)
                self.assertFalse(marker.exists())
                self.assert_core()

    def test_remove_and_purge_with_residual_config(self):
        config = '/etc/guard-test-desktop.conf'
        self.install(self.build(CORE, version='2.0', conffile=config))
        self.run_dpkg(['--remove', CORE], check=True, capture_output=True)
        status = subprocess.check_output(['dpkg-query', '--admindir=' + str(self.root / 'var/lib/dpkg'),
            '-W', '-f=${db:Status-Status}', CORE], text=True)
        self.assertEqual(status, 'config-files')
        self.install(self.build('ordinary'))
        config_path = self.root / config.lstrip('/')
        marker = self.root / 'usr/share/ordinary/marker'

        result = self.run_hook(['--purge', CORE, 'ordinary'])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('Error: Protected packages, removal blocked:', result.stderr)
        self.assertTrue(config_path.exists())
        self.assertTrue(marker.exists())

        result = self.run_hook(['--remove', CORE, 'ordinary'])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn('dpkg-package-guard: warning:', result.stderr)
        self.assertTrue(config_path.exists())
        self.assertFalse(marker.exists())

    def build(self, package, relations='', version='1.0', conffile=None, payload_paths=None):
        directory = self.directory / (package + '-' + version)
        (directory / 'DEBIAN').mkdir(parents=True, exist_ok=True)
        (directory / 'DEBIAN/control').write_text(
            f'Package: {package}\nVersion: {version}\nArchitecture: all\n'
            'Maintainer: test <test@example.invalid>\nDescription: isolated test\n' + relations)
        for path in payload_paths or (f'usr/share/{package}/marker',):
            payload = directory / path
            payload.parent.mkdir(parents=True, exist_ok=True)
            payload.write_text(f'isolated test: {package}\n')
        if conffile:
            config = directory / conffile.lstrip('/')
            config.parent.mkdir(parents=True, exist_ok=True)
            config.write_text('isolated config\n')
            (directory / 'DEBIAN/conffiles').write_text(conffile + '\n')
        deb = directory.with_suffix('.deb')
        subprocess.run(['dpkg-deb', '--build', str(directory), str(deb)], check=True, capture_output=True)
        return deb

    def run_dpkg(self, args, **kwargs):
        return subprocess.run(self.sandbox + self.base + list(map(str, args)), **kwargs)

    def install(self, deb):
        result = self.run_dpkg(['--install', deb], text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def run_hook(self, args):
        return self.run_dpkg([self.hook, *args], text=True, capture_output=True)

    def assert_core(self):
        result = subprocess.run(['dpkg-query', '--admindir=' + str(self.root / 'var/lib/dpkg'),
            '-W', '-f=${db:Status-Status}', CORE], text=True, capture_output=True, check=True)
        self.assertEqual(result.stdout, 'installed')
        self.assertTrue((self.root / 'usr/share' / CORE / 'marker').exists())

    def test_unprotected_baseline_reproduces_replacement(self):
        deb = self.build('replacement', f'Conflicts: {CORE}\nReplaces: {CORE}\n')
        self.install(deb)
        self.assertFalse((self.root / 'usr/share' / CORE / 'marker').exists())
        self.assertTrue((self.root / 'usr/share/replacement/marker').exists())

    def test_replaces_only_full_takeover(self):
        path = f'usr/share/{CORE}/marker'
        marker = self.root / path
        original = marker.read_bytes()
        replacement = self.build('replace-only', f'Replaces: {CORE}\n', payload_paths=(path,))
        for action in ('--install', '--unpack'):
            with self.subTest(action=action):
                result = self.run_hook([action, replacement])
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f'Error: Protected packages, removal blocked: {CORE}',
                              result.stderr.splitlines())
                self.assert_core()
                self.assertEqual(marker.read_bytes(), original)

    def test_replaces_only_full_takeover_without_hook(self):
        path = f'usr/share/{CORE}/marker'
        marker = self.root / path
        original = marker.read_bytes()
        replacement = self.build('replace-only', f'Replaces: {CORE}\n', payload_paths=(path,))
        self.install(replacement)
        self.assertIn(f'disappear {CORE}:all', (self.directory / 'dpkg.log').read_text())
        self.assertNotEqual(marker.read_bytes(), original)
        status = subprocess.run(['dpkg-query', '--admindir=' + str(self.root / 'var/lib/dpkg'),
                                 '-W', '-f=${db:Status-Status}', CORE], text=True, capture_output=True)
        self.assertIn(status.stdout, ('', 'not-installed'))

    def test_apt_replaces_refused_by_dpkg_hook(self):
        replacement = self.build('replace-only', f'Replaces: {CORE}\n',
                                 payload_paths=(f'usr/share/{CORE}/marker',))
        dpkg = self.directory / 'dpkg'
        dpkg.write_text('#!/bin/sh\nexec ' + shlex.join(['/usr/bin/dpkg', *self.base[1:], self.hook])
                        + ' "$@"\n')
        dpkg.chmod(0o755)
        config = self.directory / 'apt.conf'
        empty = self.directory / 'empty'
        empty.mkdir()
        sources = empty / 'sources.list'
        sources.touch()
        config.write_text(f'''
Dir::Etc::main "/dev/null";
Dir::Etc::parts "{empty}";
Dir::Etc::sourcelist "{sources}";
Dir::Etc::sourceparts "{empty}";
Dir::State "{self.directory}";
Dir::State::status "{self.root / 'var/lib/dpkg/status'}";
Dir::Cache "{self.directory}";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Dir::Log "{self.directory}";
Dir::Bin::dpkg "{dpkg}";
Debug::NoLocking "true";
''')
        marker = self.root / f'usr/share/{CORE}/marker'
        original = marker.read_bytes()
        result = subprocess.run(self.sandbox + ['apt-get', '-q', '-y', 'install', str(replacement)],
                                env=dict(os.environ, APT_CONFIG=str(config), LC_ALL='C'),
                                capture_output=True, text=True, timeout=30)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn(f'Error: Protected packages, removal blocked: {CORE}',
                      (result.stdout + result.stderr).splitlines())
        self.assert_core()
        self.assertEqual(marker.read_bytes(), original)

    def test_replaces_only_partial_or_no_overlap(self):
        path = f'usr/share/{CORE}/marker'
        extra = f'usr/share/{CORE}/extra'
        self.install(self.build(CORE, version='2.0', payload_paths=(path, extra)))
        for package, paths in (('partial', (path,)), ('disjoint', ('usr/share/disjoint/marker',))):
            with self.subTest(package=package):
                replacement = self.build(package, f'Replaces: {CORE}\n', payload_paths=paths)
                result = self.run_hook(['--unpack', replacement])
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f'Error: Protected packages, removal blocked: {CORE}',
                              result.stderr.splitlines())
                self.assert_core()
                self.assertTrue((self.root / extra).exists())

    def test_replaces_matching(self):
        self.install(self.build(CORE, f'Provides: {VIRTUAL}\n', version='1.1'))
        missing = 'guard-test-missing'
        self.write_list(self.packages, f'{CORE}\n{missing}\n')
        native = subprocess.check_output(['dpkg', '--print-architecture'], text=True).strip()
        foreign = 'arm64' if native != 'arm64' else 'amd64'
        for index, (relation, blocked) in enumerate((
                (CORE, True), (f'{CORE}:any', True), (f'{CORE}:{native}', True),
                (f'{CORE}:all', True), (f'{CORE}:{foreign}', False),
                (f'{CORE} (= 1.1)', True), (f'{CORE} (<< 1.1)', False),
                (VIRTUAL, False), (missing, False))):
            with self.subTest(relation=relation):
                deb = self.build(f'replacement-{index}', f'Replaces: {relation}\n')
                matches = guard.installation_conflicts(self.base + ['-i', str(deb)], {CORE, missing})
                self.assertEqual(bool(matches), blocked)

        upgrade = self.build(CORE, f'Replaces: {CORE}\n', version='2.0')
        result = self.run_hook(['--install', upgrade])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assert_core()

    def test_replaces_in_recursive_and_multiple_archives(self):
        archives = self.directory / 'archives with spaces'
        archives.mkdir()
        safe = self.build('ordinary').rename(archives / 'ordinary.deb')
        replacement = self.build('replacement', f'Replaces: {CORE}\n').rename(archives / 'replacement.deb')
        for args in (['-iR', archives], ['-i', '--', safe, replacement]):
            with self.subTest(args=args):
                result = self.run_hook(args)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f'Error: Protected packages, removal blocked: {CORE}',
                              result.stderr.splitlines())
                self.assertFalse((self.root / 'usr/share/ordinary/marker').exists())
                self.assert_core()

    def test_pending_and_corrupt_archive(self):
        for action, selection in (('--remove', 'deinstall'), ('--purge', 'purge')):
            result = self.run_dpkg(['--set-selections'],
                input=CORE + ' ' + selection + '\n', text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            result = self.run_hook([action, '--pending'])
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('Error: Protected packages, removal blocked:', result.stderr)
            self.assert_core()
        bad = self.directory / 'corrupt.deb'
        bad.write_text('not a deb')
        with self.assertRaises(subprocess.CalledProcessError):
            guard.installation_conflicts(['dpkg', '--root=' + str(self.root), '-i', str(bad)], {CORE})
        result = self.run_hook(['--install', bad])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('dpkg-package-guard: warning: cannot check install:', result.stderr)
        diagnostic = next(line for line in result.stderr.splitlines()
                          if line.startswith('dpkg-package-guard: warning: cannot check install:'))
        self.assertIn('dpkg-deb:', diagnostic.split('; stderr: ', 1)[1])
        self.assert_core()

    def test_replacement_blocked(self):
        deb = self.build('replacement', f'Conflicts: {CORE}\n')
        for action in ('-i', '--install', '--unpack'):
            with self.subTest(action=action):
                result = self.run_hook([action, deb])
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f'Error: Protected packages, removal blocked: {CORE}',
                              result.stderr.splitlines())
                self.assert_core()
                self.assertFalse((self.root / 'usr/share/replacement/marker').exists())

    def test_install_match_survives_later_corrupt_archive(self):
        replacement = self.build('replacement', f'Replaces: {CORE}\n')
        corrupt = self.directory / 'corrupt.deb'
        corrupt.write_text('not a deb')
        for action in ('--install', '--unpack'):
            with self.subTest(action=action):
                result = self.run_hook([action, replacement, corrupt])
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f'cannot check {action.lstrip("-")}:', result.stderr)
                self.assertIn('keeping confirmed protection matches', result.stderr)
                self.assertIn(f'Error: Protected packages, removal blocked: {CORE}',
                              result.stderr.splitlines())
                self.assertNotIn('protection skipped', result.stderr)
                self.assertFalse((self.root / 'usr/share/replacement/marker').exists())
                self.assert_core()

    def test_virtual_replacement_blocked(self):
        self.install(self.build(CORE, f'Provides: {VIRTUAL} (= 3.0)\n', version='1.1'))
        conflict = f'{VIRTUAL}:arm64 (= 3.0)'
        replacement = self.build('replacement', f'Conflicts: {conflict}\n')
        for action in ('--install', '--unpack'):
            with self.subTest(action=action):
                result = self.run_hook([action, replacement])
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f'Error: Protected packages, removal blocked: {CORE}',
                              result.stderr.splitlines())
                self.assert_core()
                self.assertFalse((self.root / 'usr/share/replacement/marker').exists())
        replacement = self.build('replacement', f'Conflicts: {conflict}\nReplaces: {CORE}\n')
        self.install(replacement)
        self.assertFalse((self.root / 'usr/share' / CORE / 'marker').exists())
        result = subprocess.run(['dpkg-query', '--admindir=' + str(self.root / 'var/lib/dpkg'),
                                 '-W', '-f=${db:Status-Status}', CORE], text=True, capture_output=True)
        self.assertIn(result.stdout, ('', 'not-installed', 'config-files'))
        self.assertTrue((self.root / 'usr/share/replacement/marker').exists())

    def test_virtual_versions_and_upgrade(self):
        self.install(self.build(CORE, f'Provides: {VIRTUAL}, versioned-session (= 3.0)\n', version='1.1'))
        self.install(self.build('guard-unprotected', 'Provides: unrelated-session\n'))
        for relation, blocked in ((VIRTUAL, True), (VIRTUAL + ' (<< 4.0)', False),
                                  ('versioned-session', True), ('versioned-session (<< 4.0)', True),
                                  ('versioned-session (= 1.1)', False), ('versioned-session (>> 4.0)', False),
                                  ('unrelated-session', False), ('missing-session', False)):
            with self.subTest(relation=relation):
                deb = self.build('replacement', f'Conflicts: {relation}\n')
                self.assertEqual(bool(guard.installation_conflicts(self.base + ['-i', str(deb)], {CORE})), blocked)
        upgrade = self.build(CORE, f'Provides: {VIRTUAL}\nConflicts: {VIRTUAL}\n', version='2.0')
        result = self.run_hook(['--install', upgrade])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assert_core()

    def test_recursive_and_multiple(self):
        archives = self.directory / 'archives with spaces'
        archives.mkdir()
        deb = self.build('replacement', f'Conflicts: {CORE}\n')
        deb.rename(archives / 'replacement.deb')
        result = self.run_hook(['-iR', archives])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('Error: Protected packages, removal blocked:', result.stderr)
        safe = self.build('ordinary')
        result = self.run_hook(['-i', '--', safe, archives / 'replacement.deb'])
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.root / 'usr/share/ordinary/marker').exists())
        self.assert_core()

    def test_normal_and_upgrade(self):
        for deb in (self.build('ordinary'), self.build(CORE), self.build(CORE, version='2.0')):
            result = self.run_hook(['-i', deb])
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assert_core()

    def test_skip_same_version(self):
        addon = self.build('addon')
        self.install(addon)
        safe_addon = addon.rename(self.directory / 'safe-addon.deb')
        conflicting_addon = self.build('addon', f'Conflicts: {CORE}\n')
        baseline = self.run_dpkg(['-iE', conflicting_addon], text=True, capture_output=True)
        self.assertEqual(baseline.returncode, 0, baseline.stdout + baseline.stderr)
        self.assert_core()

        for options, ordinary in ((['-iE'], 'ordinary-install'),
                                  (['--unpack', '--skip-same-version'], 'ordinary-unpack')):
            with self.subTest(options=options):
                archive = self.build(ordinary)
                marker = self.root / 'usr/share' / ordinary / 'marker'
                result = self.run_hook(options + [conflicting_addon, archive])
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('Error: Protected packages, removal blocked:', result.stderr)
                self.assertFalse(marker.exists())
                result = self.run_hook(options + [safe_addon, archive])
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertNotIn('dpkg-package-guard: warning:', result.stderr)
                self.assertTrue(marker.exists())
                self.assert_core()

    def test_relation_matching(self):
        for relation, blocked in ((CORE, True), (CORE + ' (>= 1.0)', True),
                                  (CORE + ' (>> 1.0)', False), (CORE + ' (<< 2.0)', True),
                                  (CORE + ' (<= 0.9)', False), (CORE + ' (= 1.0)', True),
                                  (CORE + ':any', True), (CORE + ':arm64', False), ('unrelated', False)):
            with self.subTest(relation=relation):
                deb = self.build('replacement', 'Conflicts: ' + relation + '\n')
                argv = ['dpkg', '--admindir=' + str(self.root / 'var/lib/dpkg'), '-i', str(deb)]
                self.assertEqual(bool(guard.installation_conflicts(argv, {CORE})), blocked)

    def test_empty_and_disabled_policy(self):
        for setting, packages in (('true', '# no protected packages\n'),
                                  ('false', CORE + '\n')):
            with self.subTest(setting=setting, packages=packages):
                self.setting.write_text(setting)
                self.write_list(self.packages, packages)
                # Reinstall first; the following removal must be allowed by the hook.
                self.install(self.build(CORE))
                result = self.run_hook(['--remove', CORE])
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertNotIn('dpkg-package-guard: warning:', result.stderr)
                self.assertFalse((self.root / 'usr/share' / CORE / 'marker').exists())

    def test_invalid_switch_warns_and_skips_protection(self):
        self.setting.write_text('invalid\n')
        result = self.run_hook(['--remove', CORE])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('protection skipped for this invocation', result.stderr)
        self.assertFalse((self.root / 'usr/share' / CORE / 'marker').exists())

    def test_policy_reloaded(self):
        result = self.run_hook(['--remove', CORE])
        self.assertIn('Error: Protected packages, removal blocked:', result.stderr)
        self.assert_core()
        self.write_list(self.packages, 'other-package\n')
        result = self.run_hook(['--remove', CORE])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.root / 'usr/share' / CORE / 'marker').exists())

    def test_missing_archive_and_removal(self):
        result = self.run_hook(['-i', self.directory / 'missing.deb'])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('dpkg-package-guard: warning: cannot check install:', result.stderr)
        for action in ('--remove', '--purge'):
            result = self.run_hook([action, CORE])
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('Error: Protected packages, removal blocked:', result.stderr)
            self.assert_core()


if __name__ == '__main__':
    unittest.main()
