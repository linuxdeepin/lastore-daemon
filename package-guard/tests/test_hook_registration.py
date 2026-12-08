"""Run the shipped registration commands against disposable package state."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
ETC = ROOT / 'etc'
HOOK_DIR = '/usr/libexec/lastore-daemon'
CASES = (
    ('missing', True, False),
    ('dangling', True, False),
    ('non-executable', True, False),
    ('executable', True, True),
    ('symlink', True, True),
    ('refusal', False, True),
    ('missing-interpreter', True, False),
    ('missing-module', True, False),
    ('crash', True, False),
    ('signal', True, False),
)
WARNINGS = {'missing-interpreter': 127, 'missing-module': 1, 'crash': 1, 'signal': 143}


class HookRegistrationTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix='guard-registration-')
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.wrapper = self.root / 'guard'
        self.marker = self.root / 'hook-ran'

    def registration(self, path):
        config = (ETC / path).read_text()
        original = f'{HOOK_DIR}/guard'
        self.assertIn(original, config)
        return config.replace(original, str(self.wrapper))

    def set_hook(self, mode, case, body):
        checker = self.root / f'{mode}-package-guard'
        checker.unlink(missing_ok=True)
        self.marker.unlink(missing_ok=True)
        self.wrapper.unlink(missing_ok=True)
        if case == 'missing':
            return
        if case == 'dangling':
            self.wrapper.symlink_to(self.root / 'missing')
            return
        target = self.wrapper
        if case == 'symlink':
            target = self.root / 'target'
            self.wrapper.symlink_to(target)
        target.write_bytes((ROOT / HOOK_DIR.lstrip('/') / 'guard').read_bytes())
        target.chmod(0o644 if case == 'non-executable' else 0o755)
        if case == 'missing-interpreter':
            checker.write_text(f'#!{self.root}/missing-interpreter\n')
        elif case == 'missing-module':
            checker.write_text('#!/usr/bin/python3\nimport unavailable_guard_test_module\n')
        elif case == 'crash':
            checker.write_text('#!/usr/bin/python3\nraise RuntimeError("guard crashed")\n')
        elif case == 'signal':
            checker.write_text('#!/bin/sh\nkill -TERM $$\n')
        else:
            status = 42 if case == 'refusal' else 0
            checker.write_text(f'#!/bin/sh\nset -eu\n{body}\nexit {status}\n')
        checker.chmod(0o755)

    def test_apt_registration(self):
        config = self.root / 'apt.conf'
        status = self.root / 'status'
        protocol = self.root / 'protocol'
        dpkg = self.root / 'dpkg'
        dpkg_ran = self.root / 'dpkg-ran'
        packages = [f'guard-test-{number:04d}-' + 'x' * 180 for number in range(1000)]
        status.write_text(''.join(
            f'Package: {package}\nStatus: install ok installed\nPriority: optional\n'
            'Section: misc\nArchitecture: all\nVersion: 1\n'
            'Maintainer: Test <test@example.invalid>\nDescription: Guard test\n\n'
            for package in packages))
        dpkg.write_text(f'#!/bin/sh\ncase " $* " in\n  *" --remove "*) touch "{dpkg_ran}";;\nesac\n')
        dpkg.chmod(0o755)
        config.write_text(f'''
Dir::Etc::main "/dev/null";
Dir::Etc::parts "-";
Dir::Etc::sourcelist "/dev/null";
Dir::Etc::sourceparts "-";
Dir::State "{self.root}";
Dir::State::status "{status}";
Dir::Cache "{self.root}";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Dir::Log "{self.root}";
Dir::Bin::dpkg "{dpkg}";
Debug::NoLocking "true";
''' + self.registration('apt/apt.conf.d/80deepin-package-guard'))
        for case, allowed, invoked in CASES:
            with self.subTest(case=case):
                dpkg_ran.unlink(missing_ok=True)
                self.set_hook('apt', case, f'touch "{self.marker}"\ncat >"{protocol}"')
                result = subprocess.run(
                    ['apt-get', '-q', '-y', 'remove', *packages],
                    env=dict(os.environ, APT_CONFIG=str(config), LC_ALL='C'),
                    capture_output=True, text=True, timeout=30)
                self.assertEqual(result.returncode == 0, allowed, result.stderr)
                self.assertEqual(dpkg_ran.exists(), allowed, result.stderr)
                self.assertEqual(self.marker.exists(), invoked, result.stderr)
                self.assert_warning('apt', case, result.stderr)
                self.assertNotIn('VERSION 2', result.stdout)
                if invoked:
                    payload = protocol.read_text()
                    self.assertTrue(payload.startswith('VERSION 2\n'))
                    self.assertGreater(len(payload), 128 * 1024)
                    self.assertIn(f'{packages[-1]} 1 > - **REMOVE**\n', payload)

    def test_dpkg_registration(self):
        admin = self.root / 'db'
        admin.mkdir()
        (admin / 'status').touch()
        config = self.registration('dpkg/dpkg.cfg.d/deepin-package-guard')
        (self.root / '.dpkg.cfg').write_text(config)
        for case, allowed, invoked in CASES:
            with self.subTest(case=case):
                self.set_hook('dpkg', case, f'touch "{self.marker}"')
                result = subprocess.run(
                    ['dpkg', f'--root={self.root}', f'--admindir={admin}',
                     f'--log={self.root / "dpkg.log"}', '--force-not-root',
                     '--no-triggers', '--remove', 'guard-absent'],
                    env=dict(os.environ, HOME=str(self.root), LC_ALL='C'),
                    capture_output=True, text=True, timeout=10)
                self.assertEqual(result.returncode == 0, allowed, result.stderr)
                self.assertEqual(self.marker.exists(), invoked, result.stderr)
                self.assert_warning('dpkg', case, result.stderr)

    def assert_warning(self, tool, case, stderr):
        warning = f'{tool}-package-guard: warning: hook exited with status'
        if case in WARNINGS:
            self.assertIn(f'{warning} {WARNINGS[case]}', stderr)
        else:
            self.assertFalse(any(line.startswith(warning) for line in stderr.splitlines()), stderr)
