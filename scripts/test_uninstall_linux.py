#!/usr/bin/env python3
"""Run the standalone Linux uninstaller against a temp home.

Nothing here touches a real systemd. systemctl, sudo and id are stubs first on
the PATH, and the script's two system paths point into the temp directory.
"""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from installer_testlib import DASH

UNINSTALLER = Path(__file__).resolve().parent / "Provider_Uninstall_Linux.sh"
SHELL = DASH

STUBS = {
    "id": 'case "$1" in -un) echo alice ;; -u) echo 1000 ;; esac\n',
    "sudo": '[ -z "${SUDO_FAILS:-}" ] || exit 1\nexec "$@"\n',
    # each call is logged with what was still installed at that moment
    "systemctl": '''installed=gone
[ ! -e "$HOME/.local/share/urnetwork-provider/bin/urnetwork" ] || [ ! -e "$HOME/.urnetwork/jwt" ] || installed=present
echo "$installed $*" >> "$ROOT/systemctl-calls"
case "$*" in *"${SYSTEMCTL_FAILS:-no such call}"*) exit 1 ;; esac
exit 0
''',
}


class UninstallLinux(unittest.TestCase):
    def uninstall(self, root, system_user="alice", prepare=None, args=(), **env):
        """Installs a fake provider with both services and runs the script."""
        home = root / "home"
        units = root / "units"
        requests = root / "requests"
        user_units = home / ".config/systemd/user"
        stubs = root / "stubs"
        for d in (home / ".local/share/urnetwork-provider/bin", home / ".urnetwork", units, requests, user_units, stubs):
            d.mkdir(parents=True)
        (home / ".local/share/urnetwork-provider/bin/urnetwork").write_text("binary")
        (home / ".urnetwork/jwt").write_text("login")
        (home / ".bashrc").write_text("keep\n")
        (units / "urnetwork.service").write_text(
            f"# Installed by urnet-tools --system. Remove with: urnet-tools uninstall\n[Service]\nUser={system_user}\n"
        )
        (units / "urnetwork-restart.path").write_text("[Path]\n")
        for unit in ("urnetwork.service", "urnetwork-update.service", "urnetwork-update.timer"):
            (user_units / unit).write_text("[Unit]\n")
        for name, body in STUBS.items():
            (stubs / name).write_text("#!/bin/sh\n" + body)
            (stubs / name).chmod(0o755)

        text = UNINSTALLER.read_text()
        for real, fake in (("/etc/systemd/system", units), ("/var/lib/urnetwork-requests", requests), ("/usr/local", root / "local")):
            self.assertIn(real, text)
            text = text.replace(real, str(fake))
        script = root / "uninstall.sh"
        script.write_text(text)
        if prepare:
            prepare(home)
        result = subprocess.run(
            [SHELL, str(script), *args],
            env={"HOME": str(home), "ROOT": str(root), "PATH": f"{stubs}:/usr/bin:/bin", **env},
            text=True,
            capture_output=True,
        )
        calls = root / "systemctl-calls"
        return result, home, units, calls.read_text().splitlines() if calls.exists() else []

    def test_the_services_stop_before_the_files_go(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, home, units, calls = self.uninstall(Path(tmp))
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn("present disable --now urnetwork.service", calls)
            self.assertIn("present --user disable --now urnetwork.service", calls)
            self.assertIn("present --user disable --now urnetwork-update.timer", calls)
            self.assertFalse((home / ".local/share/urnetwork-provider").exists())
            self.assertFalse((home / ".urnetwork").exists())
            self.assertEqual(list(units.iterdir()), [])
            self.assertEqual(list((home / ".config/systemd/user").iterdir()), [])
            self.assertEqual((home / ".bashrc").read_text(), "keep\n")
            self.assertIn("Uninstallation successful", result.stdout)

    def test_its_own_links_and_path_blocks_are_removed(self):
        block = "# == urnetwork-provider start\nexport PATH=x\n# == urnetwork-provider end\n"

        def prepare(home):
            links = home / ".local/bin"
            links.mkdir(parents=True)
            (links / "urnet-tools").symlink_to(home / ".local/share/urnetwork-provider/bin/urnet-tools")
            (links / "provider").symlink_to("/opt/other/provider")
            (home / ".profile").write_text("before\n" + block + "after\n")
            (home / ".zshrc").write_text("# == urnetwork-provider start\nunfinished\n")

        with tempfile.TemporaryDirectory() as tmp:
            result, home, _, _ = self.uninstall(Path(tmp), prepare=prepare, args=("-y",))
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertFalse((home / ".local/bin/urnet-tools").is_symlink())
            self.assertTrue((home / ".local/bin/provider").is_symlink(), "another program's link")
            self.assertEqual((home / ".profile").read_text(), "before\nafter\n")
            self.assertEqual((home / ".zshrc").read_text(), "# == urnetwork-provider start\nunfinished\n")

    def test_the_launchers_and_roots_copy_go_with_their_install(self):
        def launcher(bin_dir):
            return f"#!/bin/sh\n# urnet-tools launcher, written by the installer\n# x\nbin='{bin_dir}'\n"

        for case, left in {
            "ours": ["urnetwork-other"],
            "another install": ["urlogs", "urnet-tools", "urnetwork-other", "urtop"],
            "a foreign file": ["urlogs", "urnetwork-other"],
        }.items():
            def prepare(home):
                bin_dir = home.parent / "local/bin"
                tool = home.parent / "local/libexec/urnetwork/urnet-tools"
                bin_dir.mkdir(parents=True)
                tool.parent.mkdir(parents=True)
                tool.write_text("root's copy")
                (bin_dir / "urnetwork-other").write_text("not ours")
                source = "/opt/other/bin" if case == "another install" else home / ".local/share/urnetwork-provider/bin"
                for name in ("urnet-tools", "urtop", "urlogs"):
                    (bin_dir / name).write_text(launcher(source))
                if case == "a foreign file":
                    (bin_dir / "urlogs").write_text("theirs")

            with self.subTest(case), tempfile.TemporaryDirectory() as tmp:
                result, home, _, _ = self.uninstall(Path(tmp), prepare=prepare)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(sorted(p.name for p in (Path(tmp) / "local/bin").iterdir()), left)
                self.assertEqual((Path(tmp) / "local/libexec/urnetwork").exists(), case == "another install")

    def test_a_system_service_that_does_not_stop_keeps_everything(self):
        for name, env in {
            "no sudo": {"SUDO_FAILS": "1"},
            "systemctl fails": {"SYSTEMCTL_FAILS": "disable --now urnetwork.service"},
        }.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                result, home, units, calls = self.uninstall(Path(tmp), **env)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertTrue((home / ".local/share/urnetwork-provider/bin/urnetwork").exists())
                self.assertTrue((home / ".urnetwork/jwt").exists())
                self.assertTrue((units / "urnetwork.service").exists())
                self.assertTrue((home / ".config/systemd/user/urnetwork.service").exists())
                self.assertFalse([c for c in calls if "--user" in c], calls)
                self.assertNotIn("Uninstallation successful", result.stdout)
                self.assertIn("nothing was removed", result.stderr)

    def test_a_user_service_that_does_not_stop_keeps_the_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, home, units, calls = self.uninstall(
                Path(tmp), system_user="bob", SYSTEMCTL_FAILS="--user disable --now urnetwork.service"
            )
            self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertTrue((home / ".local/share/urnetwork-provider/bin/urnetwork").exists())
            self.assertTrue((home / ".urnetwork/jwt").exists())
            self.assertTrue((home / ".config/systemd/user/urnetwork.service").exists())
            self.assertNotIn("Uninstallation successful", result.stdout)
            self.assertIn("were kept", result.stderr)

    def test_another_users_system_service_is_left_alone(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, home, units, calls = self.uninstall(Path(tmp), system_user="bob", SUDO_FAILS="1")
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertTrue((units / "urnetwork.service").exists())
            self.assertFalse([c for c in calls if "--user" not in c], calls)
            self.assertFalse((home / ".urnetwork").exists())


if __name__ == "__main__":
    unittest.main()
