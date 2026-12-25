#!/usr/bin/env python3
"""Tests for the container supervision loops in docker/scripts.

The real shell functions run in a scratch directory with a stub provider. Time,
sleeps, process lookups and signals are stubbed, so nothing outside the scratch
directory is read, started or signalled.
"""
import pathlib
import re
import shutil
import subprocess
import tempfile
import unittest

SCRIPTS = pathlib.Path(__file__).resolve().parent.parent / "docker" / "scripts"
SHARED = (SCRIPTS / "provider_common.sh").exists()

STUBS = r"""
log() { printf '%s\n' "$*"; }
curl() { return 1; }
pgrep() { return 1; }
pkill() { return 1; }
ps() { :; }
A_SYS_ARCH=test
"""


def script_for(mode):
    if mode == "pelican":
        return "pelican_panel.sh"
    return "provider_common.sh" if SHARED else "start_" + mode + ".sh"


class Sandbox:
    """A copy of docker/scripts that can be sourced without running main."""

    def __init__(self, case, mode):
        self.mode = mode
        self.root = pathlib.Path(tempfile.mkdtemp(prefix="supervisor-"))
        case.addCleanup(shutil.rmtree, self.root, True)
        self.app = self.root / "app"
        self.state = self.root / "home" / ".urnetwork"
        self.app.mkdir()
        self.state.mkdir(parents=True)
        for path in SCRIPTS.glob("*.sh"):
            shutil.copy(path, self.root / path.name)
        name = script_for(mode)
        text = (SCRIPTS / name).read_text()
        text, count = re.subn(r'(?m)^APP_DIR="/app"$', 'APP_DIR="%s"' % self.app, text)
        case.assertEqual(count, 1, "APP_DIR in " + name)
        if mode == "pelican":
            text, count = re.subn(r"(?ms)^# Main$.*\Z", "", text)
            case.assertEqual(count, 1, "main section in " + name)
        elif not SHARED:
            text, count = re.subn(r'(?m)^main "\$@"$', "", text)
            case.assertEqual(count, 1, "main call in " + name)
        self.library = self.root / "library.sh"
        self.library.write_text(text)

    def run(self, body, env=None, timeout=30):
        driver = self.root / "driver.sh"
        driver.write_text("set -e\n. ./library.sh\n" + STUBS + body)
        flavor = "nightly" if self.mode == "nightly" else "stable"
        full_env = {
            "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
            "HOME": str(self.root / "home"),
            "SANDBOX": str(self.root),
            "PROVIDER_MODE": self.mode,
            "PROVIDER_FLAVOR": flavor,
            "USER_AUTH": "user@example.net",
            "PASSWORD": "pw",
        }
        full_env.update(env or {})
        try:
            done = subprocess.run(
                ["sh", str(driver)], cwd=self.root, env=full_env, text=True,
                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)
        except subprocess.TimeoutExpired as error:
            output = error.stdout or b""
            if isinstance(output, bytes):
                output = output.decode(errors="replace")
            raise AssertionError("the supervisor did not end:\n" + output[-2000:])
        return done.returncode, done.stdout


class NightlyWatcherTest(unittest.TestCase):
    def test_watcher_updates_and_never_starts_a_second_supervisor(self):
        # The provider is down at UPDATE_TIME (ps finds nothing), which is what
        # a crash wait or a login wait looks like to the watcher.
        sandbox = Sandbox(self, "nightly")
        code, output = sandbox.run(r"""
date() { case "$*" in +%H:%M) echo "$UPDATE_TIME" ;; *) command date "$@" ;; esac; }
sleep() { command sleep 0.05; }
for f in func_get_architecture func_check_dir func_check_credentials func_check_proxy \
         func_report_identity func_ip_checker func_start_vnstat func_choose_network; do
  eval "$f() { :; }"
done
func_check_update() { echo update >> "$SANDBOX/calls"; }
func_do_login() { echo login >> "$SANDBOX/calls"; }
func_start_provider() {
  echo start >> "$SANDBOX/calls"
  # The main loop is still supervising while the watcher gets several rounds.
  i=0
  while [ "$(grep -c '^update$' "$SANDBOX/calls")" -lt 4 ] && [ "$i" -lt 200 ]; do
    command sleep 0.05
    i=$((i + 1))
  done
}
func_bootstrap
kill "$WATCHER_PID" 2>/dev/null || true
""")
        self.assertEqual(code, 0, output)
        calls = (sandbox.root / "calls").read_text().split()
        self.assertEqual(calls.count("start"), 1, "supervision loops started: %s" % calls)
        self.assertEqual(calls.count("login"), 1, "logins started: %s" % calls)
        self.assertGreaterEqual(calls.count("update"), 4, output)


if __name__ == "__main__":
    unittest.main()
