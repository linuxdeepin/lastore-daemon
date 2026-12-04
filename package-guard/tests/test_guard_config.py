"""Shared policy contract and APT protocol tests; never access system policy."""
from contextlib import redirect_stderr
import errno
import importlib.util
import importlib.machinery
import io
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch


HERE = Path(__file__).resolve().parent
HOOK_DIR = HERE.parents[1] / 'usr' / 'libexec' / 'lastore-daemon'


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
        self.packages = self.directory / 'protected-packages.list'
        self.packages.write_text('dde-shell\n', encoding='utf-8')
        query = patch('subprocess.run', return_value=subprocess.CompletedProcess(
            DCONFIG_COMMAND, 0, b'true\n', b''))
        self.query = query.start()
        self.addCleanup(query.stop)

    def policy(self, hook, expected, warning=False):
        error = io.StringIO()
        with redirect_stderr(error):
            actual = hook.load_protected_packages(self.packages)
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
            self.packages.write_text(content, encoding='utf-8')
            for hook in (apt, dpkg):
                with self.subTest(hook=hook.__name__, content=content):
                    self.policy(hook, expected)

    def test_only_true_enables_protection(self):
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
                self.assert_dconfig_disabled(warning=False)

    def test_invalid_dconfig_values_skip_protection(self):
        for output in (b'TRUE', b'', b'true\nextra', b'\xff'):
            with self.subTest(output=output):
                self.query.return_value.stdout = output
                self.assert_dconfig_disabled()

    def test_failed_dconfig_query_skips_protection(self):
        for failure in (FileNotFoundError('test missing CLI'), PermissionError('test permission denied'),
                        subprocess.TimeoutExpired(DCONFIG_COMMAND, 3600),
                        subprocess.CalledProcessError(1, DCONFIG_COMMAND, output=b'true\n')):
            with self.subTest(failure=failure):
                self.query.side_effect = failure
                self.assert_dconfig_disabled()

    def assert_dconfig_call(self):
        self.query.assert_called_once_with(DCONFIG_COMMAND, capture_output=True, check=True,
                                           timeout=3600)

    def test_invalid_list_lines_are_skipped(self):
        for bad in ('dde-shell:amd64', 'dde-*', 'Dde-shell', 'dde-shell (>= 1)',
                    'dde-shell # comment', '; comment', 'two packages', '-name', 'a'):
            self.packages.write_text('lightdm\n' + bad + '\n', encoding='utf-8')
            for hook in (apt, dpkg):
                with self.subTest(hook=hook.__name__, bad=bad):
                    self.policy(hook, {'lightdm'}, warning=True)

    def test_undecodable_package_list_skips_protection(self):
        self.packages.write_bytes(b'\xff')
        for hook in (apt, dpkg):
            self.policy(hook, set(), warning=True)

    def assert_dconfig_disabled(self, warning=True):
        payload = 'VERSION 1\n' + 'x' * 200000
        stream = io.StringIO(payload)
        with patch('builtins.open') as opened:
            self.query.reset_mock()
            with redirect_stderr(io.StringIO()) as error:
                self.assertEqual(apt.main(self.packages, stream), 0)
            self.assertEqual(stream.tell(), len(payload))
            self.assert_dconfig_warning(apt, error.getvalue(), warning)
            self.assert_dconfig_call()
            for action in ('remove', 'purge', 'install', 'unpack'):
                self.query.reset_mock()
                with patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': action}), \
                        patch.object(dpkg, 'find_dpkg_argv') as arguments, \
                        patch.object(dpkg, 'checked_output') as database, \
                        redirect_stderr(io.StringIO()) as error:
                    self.assertEqual(dpkg.main(self.packages), 0)
                    arguments.assert_not_called()
                    database.assert_not_called()
                self.assert_dconfig_warning(dpkg, error.getvalue(), warning)
                self.assert_dconfig_call()
            opened.assert_not_called()

    def assert_dconfig_warning(self, hook, error, warning):
        if warning:
            self.assertIn(hook.__name__ + ': warning: DConfig package-guard-enabled', error)
        else:
            self.assertEqual(error, '')

    def test_package_list_io_errors_allow_operations(self):
        original = self.packages.read_bytes()
        self.packages.unlink()
        self.assert_package_list_error(os.strerror(errno.ENOENT))
        self.packages.mkdir()
        self.assert_package_list_error(os.strerror(errno.EISDIR))
        self.packages.rmdir()
        self.packages.write_bytes(original)
        with self.deny_read(self.packages):
            self.assert_package_list_error('test permission denied')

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
            self.assertEqual(apt.main(self.packages, stream), 0)
            self.assertEqual(stream.tell(), len(content))
            self.assertIn(f'apt-package-guard: warning: {self.packages}', error.getvalue())
            self.assertIn(reason, error.getvalue())
        for action in ('remove', 'purge', 'install', 'unpack'):
            with self.subTest(hook='dpkg', action=action, reason=reason), \
                    patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': action}), \
                    patch.object(dpkg, 'find_dpkg_argv') as arguments, \
                    patch.object(dpkg, 'checked_output') as database, \
                    redirect_stderr(io.StringIO()) as error:
                self.assertEqual(dpkg.main(self.packages), 0)
                arguments.assert_not_called()
                database.assert_not_called()
                self.assertIn(f'dpkg-package-guard: warning: {self.packages}', error.getvalue())
                self.assertIn(reason, error.getvalue())

    def test_valid_entry_still_blocks_with_invalid_line(self):
        self.packages.write_text('invalid:name\ndde-shell\n', encoding='utf-8')
        with redirect_stderr(io.StringIO()) as error:
            self.assertEqual(apt.main(self.packages, io.StringIO(
                'VERSION 2\n\ndde-shell 1 > - **REMOVE**\n')), 1)
            self.assertIn('refusing removal of: dde-shell', error.getvalue())
        with patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': 'remove'}), \
                patch.object(dpkg, 'find_dpkg_argv', return_value=['dpkg', '-r', 'dde-shell']), \
                redirect_stderr(io.StringIO()) as error:
            self.assertEqual(dpkg.main(self.packages), 1)
            self.assertIn('affecting protected package(s): dde-shell', error.getvalue())

    def test_dpkg_skips_process_and_database_work(self):
        self.packages.write_text('')
        for action in ('remove', 'purge', 'install', 'unpack'):
            with self.subTest(action=action), \
                    patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': action}), \
                    patch.object(dpkg, 'find_dpkg_argv') as arguments, \
                    patch.object(dpkg, 'checked_output') as database, \
                    redirect_stderr(io.StringIO()) as error:
                self.assertEqual(dpkg.main(self.packages), 0)
                arguments.assert_not_called()
                database.assert_not_called()
                self.assertEqual(error.getvalue(), '')

    def test_dpkg_unrelated_action_does_not_read_config(self):
        with patch.dict(dpkg.os.environ, {'DPKG_HOOK_ACTION': 'configure'}), \
                patch.object(dpkg, 'load_protected_packages') as loader:
            self.assertEqual(dpkg.main(self.packages), 0)
            loader.assert_not_called()
            self.query.assert_not_called()


class AptTest(PolicyFiles):
    def run_apt(self, text):
        stream = io.StringIO(text)
        error = io.StringIO()
        with redirect_stderr(error):
            code = apt.main(self.packages, stream)
        return code, error.getvalue(), stream

    def test_protocol(self):
        for body, code in (
                ('dde-shell 1 > - **REMOVE**\n', 1),
                ('dde-shell:amd64 1 > - **REMOVE**\n', 1),
                ('other-package 1 > - **REMOVE**\n', 0),
                ('dde-shell 1 = 1 **CONFIGURE**\n', 0),
                ('dde-shell 1 = 1 /tmp/package.deb\n', 0),
                ('dde-shell 1 > - **REMOVE**\nother-package 1 > - **REMOVE**\n', 1)):
            with self.subTest(body=body):
                actual, error, _ = self.run_apt('VERSION 2\nAPT::Architecture=amd64\n\n' + body)
                self.assertEqual(actual, code)
                if '**REMOVE**' in body and body.startswith('dde-shell'):
                    self.assertIn('refusing removal of: dde-shell', error)

    def test_protocol_failure_diagnostics(self):
        for text, reason in (
                ('VERSION 1\n', "expected protocol VERSION 2, got 'VERSION 1'"),
                ('VERSION 2\nmissing terminator\n', 'missing configuration terminator'),
                ('VERSION 2\n\nother-package 1 > - **REMOVE**\nmalformed record\n',
                 'action record 2 has 2 fields, expected 5')):
            with self.subTest(reason=reason):
                code, error, _ = self.run_apt(text)
                self.assertEqual(code, 1)
                self.assertIn('cannot check transaction: ' + reason, error)
                self.assertNotIn('malformed record', error)

    def test_skipped_protection_drains_malformed_input(self):
        for packages, warning in (('# empty\n', False), ('invalid:name\n', True)):
            self.packages.write_text(packages)
            content = 'VERSION 1\n' + 'x' * 200000
            code, error, stream = self.run_apt(content)
            self.assertEqual(code, 0)
            self.assertEqual(stream.tell(), len(content))
            self.assertEqual(bool(error), warning)

    def test_main_reloads_policy(self):
        text = 'VERSION 2\n\ndde-shell 1 > - **REMOVE**\n'
        self.assertEqual(self.run_apt(text)[0], 1)
        self.packages.write_text('other-package\n')
        self.assertEqual(self.run_apt(text)[0], 0)
        self.packages.write_text('dde-shell\n')
        self.assertEqual(self.run_apt(text)[0], 1)


if __name__ == '__main__':
    unittest.main()
