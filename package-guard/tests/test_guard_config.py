"""Shared policy contract and APT protocol tests; never access system policy."""
import base64
from contextlib import redirect_stderr
import importlib.util
import importlib.machinery
import io
import os
from pathlib import Path
import subprocess
from subprocess import run as run_command
import sys
import tempfile
import unittest
from unittest.mock import patch


HERE = Path(__file__).resolve().parent
HOOK_DIR = HERE.parents[1] / 'usr' / 'libexec' / 'lastore-daemon'
sys.path.insert(0, str(HOOK_DIR))


def load_hook(name):
    filename = name
    path = HOOK_DIR / filename
    loader = importlib.machinery.SourceFileLoader(name, str(path))
    spec = importlib.util.spec_from_loader(name, loader)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


apt = load_hook('apt-package-guard')
dpkg = load_hook('dpkg-package-guard')
DCONFIG_COMMAND = ['/usr/bin/dde-dconfig', 'get', '-a', 'org.deepin.dde.lastore',
                   '-r', 'org.deepin.dde.lastore', '-k', 'package-guard-enabled']


class PolicyFiles(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix='guard-policy-')
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)
        self.packages = self.directory / 'default.list'
        self.write_list(self.packages, 'dde-shell\n')
        query = patch('subprocess.run', return_value=subprocess.CompletedProcess(
            DCONFIG_COMMAND, 0, b'true\n', b''))
        self.query = query.start()
        self.addCleanup(query.stop)

    def write_list(self, path, content):
        path.write_bytes(base64.encodebytes(content.encode('utf-8')))

    def policy(self, hook, expected, warning=False):
        error = io.StringIO()
        with redirect_stderr(error):
            actual = hook.load_protected_packages(self.directory)
        self.assertEqual(actual, expected)
        if warning:
            self.assertIn(hook.__name__ + ': warning:', error.getvalue())
            self.assertIn(str(self.directory), error.getvalue())
        else:
            self.assertEqual(error.getvalue(), '')


class PolicyTest(PolicyFiles):
    def test_valid_lists_and_reload(self):
        for content, expected in (
                ('  # comment\n\n dde-shell \ndde-shell\nlightdm\n', {'dde-shell', 'lightdm'}),
                ('', set()), (' \n\t\n', set()), ('# comment\n  # another\n', set()),
                ('package+suffix\npackage.name\npackage-01\n',
                 {'package+suffix', 'package.name', 'package-01'})):
            self.write_list(self.packages, content)
            for hook in (apt, dpkg):
                with self.subTest(hook=hook.__name__, content=content):
                    self.policy(hook, expected)

    def test_true_enables_protection(self):
        for output in (b'true', b' \ttrue\n'):
            self.query.return_value.stdout = output
            for hook in (apt, dpkg):
                with self.subTest(output=output, hook=hook.__name__):
                    self.query.reset_mock()
                    self.policy(hook, {'dde-shell'})
                    self.assert_dconfig_call()

    def test_false_disables_protection_without_warning(self):
        for output in (b'false', b' \tfalse\n'):
            with self.subTest(output=output):
                self.query.return_value.stdout = output
                self.assert_dconfig_disabled()

    def test_invalid_dconfig_values_skip_protection(self):
        for output in (b'TRUE', b'', b'""\n', b'true\nextra', b'\xff'):
            with self.subTest(output=output):
                self.query.return_value.stdout = output
                self.assert_dconfig_skips_protection()

    def test_failed_dconfig_query_skips_protection(self):
        for failure in (FileNotFoundError('test missing CLI'), PermissionError('test permission denied'),
                        subprocess.TimeoutExpired(DCONFIG_COMMAND, 60),
                        subprocess.CalledProcessError(1, DCONFIG_COMMAND, output=b'false\n')):
            with self.subTest(failure=failure):
                self.query.side_effect = failure
                self.assert_dconfig_skips_protection()

    def assert_dconfig_skips_protection(self):
        for hook in (apt, dpkg):
            error = io.StringIO()
            self.query.reset_mock()
            with redirect_stderr(error):
                self.assertEqual(hook.load_protected_packages(self.directory), set())
            self.assertIn(hook.__name__ + ': warning: DConfig package-guard-enabled:', error.getvalue())
            self.assertIn('protection skipped for this invocation', error.getvalue())
            self.assert_dconfig_call()

    def assert_dconfig_call(self):
        self.query.assert_called_once_with(DCONFIG_COMMAND, capture_output=True, check=True,
                                           timeout=60)

    def test_invalid_list_lines_are_skipped(self):
        for bad in ('dde-shell:amd64', 'dde-*', 'Dde-shell', 'dde-shell (>= 1)',
                    'dde-shell # comment', '; comment', 'two packages', '-name', 'a'):
            self.write_list(self.packages, 'lightdm\n' + bad + '\n')
            for hook in (apt, dpkg):
                with self.subTest(hook=hook.__name__, bad=bad):
                    self.policy(hook, {'lightdm'}, warning=True)

    def test_undecodable_package_list_skips_protection(self):
        self.packages.write_bytes(base64.b64encode(b'\xff'))
        for hook in (apt, dpkg):
            self.policy(hook, set(), warning=True)

    def assert_dconfig_disabled(self):
        payload = 'VERSION 1\n' + 'x' * 200000
        stream = io.StringIO(payload)
        with patch('builtins.open') as opened, patch.object(Path, 'lstat') as scanned:
            self.query.reset_mock()
            with redirect_stderr(io.StringIO()) as error:
                self.assertEqual(apt.main(self.directory, stream), 0)
            self.assertEqual(stream.tell(), len(payload))
            self.assertEqual(error.getvalue(), '')
            self.assert_dconfig_call()
            for action in ('remove', 'purge', 'install', 'unpack'):
                self.query.reset_mock()
                with patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': action}), \
                        patch.object(dpkg, 'find_dpkg_argv') as arguments, \
                        patch.object(dpkg, 'checked_output') as database, \
                        redirect_stderr(io.StringIO()) as error:
                    self.assertEqual(dpkg.main(self.directory), 0)
                    arguments.assert_not_called()
                    database.assert_not_called()
                self.assertEqual(error.getvalue(), '')
                self.assert_dconfig_call()
            opened.assert_not_called()
            scanned.assert_not_called()

    def test_package_list_io_errors_allow_operations(self):
        with self.deny_read(self.packages):
            self.assert_package_list_error('test permission denied')

    def test_empty_or_missing_directory(self):
        self.packages.unlink()
        for hook in (apt, dpkg):
            self.policy(hook, set())
        self.directory.rmdir()
        for hook in (apt, dpkg):
            self.policy(hook, set(), warning=True)

    def deny_read(self, target):
        real_open = open

        def denied(path, *args, **kwargs):
            if path == target:
                raise PermissionError('test permission denied')
            return real_open(path, *args, **kwargs)

        return patch('builtins.open', side_effect=denied)

    def assert_package_list_error(self, reason):
        content = 'VERSION 2\n\n' + 'other-package 1 > - **REMOVE**\n' * 8000
        stream = io.StringIO(content)
        with self.subTest(hook='apt', reason=reason), redirect_stderr(io.StringIO()) as error:
            self.assertEqual(apt.main(self.directory, stream), 0)
            self.assertEqual(stream.tell(), len(content))
            self.assertIn(f'apt-package-guard: warning: {self.packages}', error.getvalue())
            self.assertIn(reason, error.getvalue())
        for action in ('remove', 'purge', 'install', 'unpack'):
            with self.subTest(hook='dpkg', action=action, reason=reason), \
                    patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': action}), \
                    patch.object(dpkg, 'find_dpkg_argv') as arguments, \
                    patch.object(dpkg, 'checked_output') as database, \
                    redirect_stderr(io.StringIO()) as error:
                self.assertEqual(dpkg.main(self.directory), 0)
                arguments.assert_not_called()
                database.assert_not_called()
                self.assertIn(f'dpkg-package-guard: warning: {self.packages}', error.getvalue())
                self.assertIn(reason, error.getvalue())

    def test_valid_entry_still_blocks_with_invalid_line(self):
        self.write_list(self.packages, 'invalid:name\ndde-shell\n')
        with redirect_stderr(io.StringIO()) as error:
            self.assertEqual(apt.main(self.directory, io.StringIO(
                'VERSION 2\n\ndde-shell 1 > - **REMOVE**\n')), apt.EXIT_PROTECTED_PACKAGE)
            self.assertIn('dde-shell', error.getvalue())
        with patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': 'remove'}), \
                patch.object(dpkg, 'find_dpkg_argv', return_value=['dpkg', '-r', 'dde-shell']), \
                patch.object(dpkg, 'checked_output', return_value='dde-shell\tamd64\tinstalled\n'), \
                redirect_stderr(io.StringIO()) as error:
            self.assertEqual(dpkg.main(self.directory), dpkg.EXIT_PROTECTED_PACKAGE)
            self.assertIn('dde-shell', error.getvalue())

    def test_dpkg_skips_process_and_database_work(self):
        self.write_list(self.packages, '')
        for action in ('remove', 'purge', 'install', 'unpack'):
            with self.subTest(action=action), \
                    patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': action}), \
                    patch.object(dpkg, 'find_dpkg_argv') as arguments, \
                    patch.object(dpkg, 'checked_output') as database, \
                    redirect_stderr(io.StringIO()) as error:
                self.assertEqual(dpkg.main(self.directory), 0)
                arguments.assert_not_called()
                database.assert_not_called()
                self.assertEqual(error.getvalue(), '')

    def test_dpkg_unrelated_action_does_not_read_config(self):
        with patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': 'configure'}), \
                patch.object(dpkg, 'load_protected_packages') as loader:
            self.assertEqual(dpkg.main(self.directory), 0)
            loader.assert_not_called()
            self.query.assert_not_called()

    def test_drop_ins_merge_reload_and_ignore_non_regular_files(self):
        drop_in = self.directory
        extra = drop_in / 'extra.list'
        self.write_list(extra, 'dde-shell\nlightdm\n')
        self.write_list(drop_in / 'ignored.txt', 'ignored-package\n')
        nested = drop_in / 'nested.list'
        nested.mkdir()
        self.write_list(nested / 'nested.list', 'nested-package\n')
        (drop_in / 'link.list').symlink_to(nested / 'nested.list')
        os.mkfifo(drop_in / 'pipe.list')
        for hook in (apt, dpkg):
            self.policy(hook, {'dde-shell', 'lightdm'})
        self.write_list(extra, 'replacement-package\n')
        for hook in (apt, dpkg):
            self.policy(hook, {'dde-shell', 'replacement-package'})

    def test_bad_files_do_not_disable_other_lists(self):
        drop_in = self.directory
        self.write_list(drop_in / 'good.list', 'lightdm\n')
        (drop_in / 'bad.list').write_text('plain-text\n')
        for hook in (apt, dpkg):
            self.policy(hook, {'dde-shell', 'lightdm'}, warning=True)
        self.packages.write_text('dde-shell\n')
        for hook in (apt, dpkg):
            self.policy(hook, {'lightdm'}, warning=True)

    def test_drop_in_blocks_apt_removal(self):
        self.packages.unlink()
        drop_in = self.directory
        self.write_list(drop_in / 'extra.list', 'lightdm\n')
        with redirect_stderr(io.StringIO()) as error:
            self.assertEqual(apt.main(self.directory, io.StringIO(
                'VERSION 2\n\nlightdm 1 > - **REMOVE**\n')), apt.EXIT_PROTECTED_PACKAGE)
        self.assertIn('lightdm', error.getvalue())
        self.assertNotIn('warning:', error.getvalue())


class AptTest(PolicyFiles):
    def test_localized_refusal_matches_dpkg(self):
        self.write_list(self.packages, 'dde-shell\n')
        locale_directory = self.directory / 'locale'
        for language in ('zh_CN', 'zh_HK', 'zh_TW'):
            catalog = locale_directory / language / 'LC_MESSAGES' / 'lastore-daemon.mo'
            catalog.parent.mkdir(parents=True)
            source = HERE.parents[1] / 'locale' / f'{language}.po'
            run_command(['/usr/bin/msgfmt', '--check-format', '-o', str(catalog), str(source)],
                        check=True, capture_output=True)
        corrupt_locale_directory = self.directory / 'corrupt-locale'
        corrupt_catalog = corrupt_locale_directory / 'zh_CN/LC_MESSAGES/lastore-daemon.mo'
        corrupt_catalog.parent.mkdir(parents=True)
        corrupt_catalog.write_bytes(b'invalid catalog')
        cases = (
            ({'DEEPIN_LASTORE_LANG': 'zh_CN.UTF-8', 'LC_ALL': 'C'}, '错误: 受保护软件包，已阻止卸载：'),
            ({'LC_ALL': 'zh_HK.UTF-8@variant', 'LC_MESSAGES': 'zh_TW'}, '錯誤: 受保護軟件包，已阻止移除：'),
            ({'LC_MESSAGES': 'zh_TW', 'LANG': 'zh_CN'}, '錯誤: 受保護軟體套件，已阻止移除：'),
            ({'LANG': 'zh_CN'}, '错误: 受保护软件包，已阻止卸载：'),
            ({'LANG': 'en_US'}, 'Error: Protected packages, removal blocked: '),
            ({'LC_ALL': 'C', 'LANG': 'zh_CN'}, 'Error: Protected packages, removal blocked: '),
            ({'LANG': 'fr_FR.UTF-8'}, 'Error: Protected packages, removal blocked: '),
            ({}, 'Error: Protected packages, removal blocked: '),
        )
        scenarios = [(locale_directory, environment, expected) for environment, expected in cases]
        scenarios += [
            (self.directory / 'missing-locale', {'LANG': 'zh_CN'}, 'Error: Protected packages, removal blocked: '),
            (corrupt_locale_directory, {'LANG': 'zh_CN'}, 'Error: Protected packages, removal blocked: '),
        ]
        for directory, environment, expected in scenarios:
            with self.subTest(directory=directory.name, environment=environment), \
                    patch.dict(os.environ, environment, clear=True), \
                    patch('package_guard_policy.LOCALE_DIRECTORY', str(directory)):
                apt_code, apt_error, _ = self.run_apt('VERSION 2\n\ndde-shell 1 > - **REMOVE**\n')
                with patch.dict(os.environ, {'DPKG_HOOK_ACTION': 'remove'}), \
                        patch.object(dpkg, 'find_dpkg_argv', return_value=['dpkg', '-r', 'dde-shell']), \
                        patch.object(dpkg, 'checked_output', return_value='dde-shell\tamd64\tinstalled\n'), \
                        redirect_stderr(io.StringIO()) as error:
                    self.assertEqual(dpkg.main(self.directory), 42)
                self.assertEqual(apt_code, 42)
                self.assertEqual(apt_error, expected + 'dde-shell\n')
                self.assertEqual(error.getvalue(), apt_error)

    def run_apt(self, text):
        stream = io.StringIO(text)
        error = io.StringIO()
        with redirect_stderr(error):
            code = apt.main(self.directory, stream)
        return code, error.getvalue(), stream

    def test_protocol(self):
        for body, code in (
                ('dde-shell 1 > - **REMOVE**\n', 42),
                ('dde-shell:amd64 1 > - **REMOVE**\n', 42),
                ('other-package 1 > - **REMOVE**\n', 0),
                ('dde-shell 1 = 1 **CONFIGURE**\n', 0),
                ('dde-shell 1 = 1 /tmp/package.deb\n', 0),
                ('dde-shell 1 > - **REMOVE**\nother-package 1 > - **REMOVE**\n', 42)):
            with self.subTest(body=body):
                actual, error, _ = self.run_apt('VERSION 2\nAPT::Architecture=amd64\n\n' + body)
                self.assertEqual(actual, code)
                if '**REMOVE**' in body and body.startswith('dde-shell'):
                    self.assertIn('dde-shell', error)

    def test_archive_path_with_spaces(self):
        install = 'dde-shell 1 < 2 /tmp/My Downloads/dde-shell 2.deb\n'
        remove = 'dde-shell 1 > - **REMOVE**\n'
        for body, expected in ((install, 0), (install + remove, 42), (remove + install, 42)):
            with self.subTest(body=body):
                actual, error, _ = self.run_apt('VERSION 2\n\n' + body)
                self.assertEqual(actual, expected)
                if expected:
                    self.assertTrue(error.endswith('dde-shell\n'))
                    self.assertEqual(len(error.splitlines()), 1)
                else:
                    self.assertEqual(error, '')

    def test_protocol_failure_diagnostics(self):
        for text, reason in (
                ('VERSION 1\n', "expected protocol VERSION 2, got 'VERSION 1'"),
                ('VERSION 2\nmissing terminator\n', 'missing configuration terminator'),
                ('VERSION 2\n\nother-package 1 > - **REMOVE**\nmalformed record\n',
                 'action record 2 has 2 fields, expected 5')):
            with self.subTest(reason=reason):
                code, error, stream = self.run_apt(text)
                self.assertEqual(code, 0)
                self.assertEqual(stream.tell(), len(text))
                self.assertIn('warning: cannot check transaction: ' + reason, error)
                self.assertIn('protection skipped for this invocation', error)
                self.assertNotIn('malformed record', error)

    def test_confirmed_removal_survives_malformed_record(self):
        text = ('VERSION 2\n\ndde-shell 1 > - **REMOVE**\nmalformed record\n'
                'lightdm 1 > - **REMOVE**\n')
        code, error, stream = self.run_apt(text)
        self.assertEqual(code, apt.EXIT_PROTECTED_PACKAGE)
        self.assertEqual(stream.tell(), len(text))
        self.assertIn('action record 2 has 2 fields, expected 5; keeping confirmed protection matches', error)
        self.assertIn('dde-shell', error)
        self.assertNotIn('protection skipped', error)

    def test_skipped_protection_drains_malformed_input(self):
        for packages, warning in (('# empty\n', False), ('invalid:name\n', True)):
            self.write_list(self.packages, packages)
            content = 'VERSION 1\n' + 'x' * 200000
            code, error, stream = self.run_apt(content)
            self.assertEqual(code, 0)
            self.assertEqual(stream.tell(), len(content))
            self.assertEqual(bool(error), warning)

    def test_internal_error_drains_input_and_warns(self):
        content = 'VERSION 2\n\n' + 'dde-shell 1 > - **REMOVE**\n' * 8000
        with patch.object(apt, 'check_actions', side_effect=RuntimeError('unexpected guard failure')):
            code, error, stream = self.run_apt(content)
        self.assertEqual(code, 0)
        self.assertEqual(stream.tell(), len(content))
        self.assertIn('warning: cannot check transaction: unexpected guard failure', error)

    def test_main_reloads_policy(self):
        text = 'VERSION 2\n\ndde-shell 1 > - **REMOVE**\n'
        self.assertEqual(self.run_apt(text)[0], apt.EXIT_PROTECTED_PACKAGE)
        self.write_list(self.packages, 'other-package\n')
        self.assertEqual(self.run_apt(text)[0], 0)
        self.write_list(self.packages, 'dde-shell\n')
        self.assertEqual(self.run_apt(text)[0], apt.EXIT_PROTECTED_PACKAGE)


if __name__ == '__main__':
    unittest.main()
