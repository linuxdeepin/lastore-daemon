from contextlib import redirect_stderr, redirect_stdout
import io
import json
from pathlib import Path
import runpy
import subprocess
import sys
import unittest
from unittest.mock import patch


HOOK_DIR = Path(__file__).resolve().parents[2] / "usr/libexec/lastore-daemon"
sys.path.insert(0, str(HOOK_DIR))


class UpgradePolicyTest(unittest.TestCase):
    def test_reads_lists_only_before_upgrade_when_enabled(self):
        for phase, config, enabled, packages in (
            ("before", b"true\n", True, ["core-one", "core-two"]),
            ("before", b"false\n", False, []),
            ("after", b"true\n", True, []),
            ("after", b"false\n", False, []),
            ("before", b"invalid\n", None, []),
            ("after", b"invalid\n", None, []),
        ):
            with self.subTest(phase=phase, config=config):
                stdout, stderr = io.StringIO(), io.StringIO()
                with (
                    patch.object(sys, "argv", ["package-guard-upgrade-policy.py", phase]),
                    patch("package_guard_policy.load_package_lists", return_value={"core-two", "core-one"}) as load,
                    patch("subprocess.run", return_value=subprocess.CompletedProcess([], 0, config)) as query,
                    redirect_stdout(stdout),
                    redirect_stderr(stderr),
                ):
                    runpy.run_path(str(HOOK_DIR / "package-guard-upgrade-policy.py"), run_name="__main__")
                query.assert_called_once()
                self.assertEqual(load.call_count, int(bool(packages)))
                self.assertEqual(json.loads(stdout.getvalue()), {"enabled": enabled, "packages": packages})
                self.assertEqual(bool(stderr.getvalue()), enabled is None)
