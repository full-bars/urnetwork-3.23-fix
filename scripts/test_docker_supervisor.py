#!/usr/bin/env python3
"""Tests for the container supervision loops in docker/scripts.

The real shell functions run in a scratch directory with a stub provider. Time,
sleeps, process lookups and signals are stubbed, so nothing outside the scratch
directory is read, started or signalled.
"""
import base64
import json
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from installer_testlib import DASH, write_command

SCRIPTS = pathlib.Path(__file__).resolve().parent.parent / "docker" / "scripts"
SHARED = (SCRIPTS / "provider_common.sh").exists()


def stored_jwt(exp):
    """A stored account token shaped like a real one: header.payload.sig."""
    payload = base64.urlsafe_b64encode(json.dumps({"exp": exp}).encode())
    return "e30." + payload.rstrip(b"=").decode() + ".sig"


STUBS = r"""
log() { printf '%s\n' "$*"; }
curl() { return 1; }
pgrep() { return 1; }
pkill() { return 1; }
ps() { :; }
A_SYS_ARCH=test
"""

# The images install jq and the test host may not have it. jwt_verify.sh treats a
# missing jq as an invalid token. This stub answers its two calls and no others.
JQ = r"""
import json, sys
args = sys.argv[1:]
data = json.load(sys.stdin)
if args == ["empty"]:
    sys.exit(0)
if len(args) == 2 and args[0] == "-r" and args[1] in (".exp // empty", ".nbf // empty"):
    value = data.get(args[1].split()[0][1:])
    if value is not None and value is not False:
        print(value)
    sys.exit(0)
sys.exit("jq stub: unexpected arguments %r" % args)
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
        write_command(self.root / "bin", "jq", JQ, interpreter=sys.executable)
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
            "PATH": str(self.root / "bin") + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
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
                [DASH, str(driver)], cwd=self.root, env=full_env, text=True,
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


class CrashCounterTest(unittest.TestCase):
    """A generic crash must not delete a valid login."""

    def make_provider(self, sandbox, flavor="stable"):
        path = sandbox.app / ("urnetwork_test_" + flavor)
        path.write_text(
            "#!/bin/sh\n"
            "case \"$1\" in\n"
            "  auth)\n"
            "    echo auth >> \"$SANDBOX/calls\"\n"
            "    printf 'new-token' > \"$HOME/.urnetwork/jwt\"\n"
            "    echo \"Jwt written to $HOME/.urnetwork/jwt\"\n"
            "    exit 0 ;;\n"
            "  *) echo v1 ;;\n"
            "esac\n")
        path.chmod(0o755)
        return path

    def test_generic_crashes_keep_the_jwt(self):
        sandbox = Sandbox(self, "stable")
        self.make_provider(sandbox)
        jwt = sandbox.state / "jwt"
        jwt.write_text("token")
        code, output = sandbox.run(r"""
NOW=1000
date() { case "$*" in "+%s") echo "$NOW" ;; *) command date "$@" ;; esac; }
func_sleep() { :; }
func_exit_if_stopping() { :; }
resolve_provider_env_args() { PROVIDER_ENV_ARGS=""; }
func_run_provider() { code=1; }
if command -v func_start_provider_stable >/dev/null 2>&1; then
  func_start_provider_stable
else
  func_start_provider
fi
""")
        self.assertEqual(code, 1, output)
        self.assertEqual(jwt.read_text(), "token", "a generic crash deleted the stored JWT")

    def test_healthy_run_resets_the_crash_counter(self):
        sandbox = Sandbox(self, "stable")
        self.make_provider(sandbox)
        jwt = sandbox.state / "jwt"
        jwt.write_text("token")
        code, output = sandbox.run(r"""
NOW=1000
n=0
date() { case "$*" in "+%s") echo "$NOW" ;; *) command date "$@" ;; esac; }
func_sleep() { :; }
func_exit_if_stopping() { [ "$n" -ge 5 ] && exit 0; return 0; }
resolve_provider_env_args() { PROVIDER_ENV_ARGS=""; }
func_run_provider() { n=$((n+1)); code=1; NOW=$((NOW + 400)); }
if command -v func_start_provider_stable >/dev/null 2>&1; then
  func_start_provider_stable
else
  func_start_provider
fi
""")
        self.assertEqual(code, 0, output)
        self.assertEqual(jwt.read_text(), "token")

    def test_auth_error_clears_the_jwt_and_reauthenticates(self):
        sandbox = Sandbox(self, "stable")
        self.make_provider(sandbox)
        jwt = sandbox.state / "jwt"
        jwt.write_text("stale")
        code, output = sandbox.run(r"""
NOW=1000
n=0
date() { case "$*" in "+%s") echo "$NOW" ;; *) command date "$@" ;; esac; }
func_sleep() { :; }
func_exit_if_stopping() { [ "$n" -ge 2 ] && exit 0; return 0; }
resolve_provider_env_args() { PROVIDER_ENV_ARGS=""; }
func_run_provider() { n=$((n+1)); code=78; }
if command -v func_start_provider_stable >/dev/null 2>&1; then
  func_start_provider_stable
else
  func_start_provider
fi
""")
        self.assertEqual(code, 0, output)
        self.assertEqual(jwt.read_text(), "new-token", "exit 78 did not re-authenticate")
        self.assertIn("auth", (sandbox.root / "calls").read_text().split())

    def test_pelican_keeps_a_stored_jwt_on_start(self):
        sandbox = Sandbox(self, "pelican")
        self.make_provider(sandbox)
        jwt = sandbox.state / "jwt"
        token = stored_jwt(4102444800)
        jwt.write_text(token)
        code, output = sandbox.run(r"""
c=0
func_sleep() { c=$((c+1)); [ "$c" -ge 2 ] && exit 0; return 0; }
func_do_login
echo returned >> "$SANDBOX/calls"
""")
        self.assertEqual(code, 0, output)
        self.assertEqual(jwt.read_text(), token, "container start deleted the stored JWT")
        calls = sandbox.root / "calls"
        self.assertIn("returned", calls.read_text().split() if calls.exists() else [],
                      "func_do_login did not return on a stored JWT")

    def test_pelican_replaces_an_expired_stored_jwt_on_start(self):
        sandbox = Sandbox(self, "pelican")
        self.make_provider(sandbox)
        jwt = sandbox.state / "jwt"
        jwt.write_text(stored_jwt(1))
        code, output = sandbox.run(r"""
func_sleep() { :; }
func_exit_if_stopping() { :; }
func_do_login
echo returned >> "$SANDBOX/calls"
""")
        self.assertEqual(code, 0, output)
        self.assertEqual(jwt.read_text(), "new-token", "an expired stored JWT was kept")
        calls = sandbox.root / "calls"
        self.assertIn("returned", calls.read_text().split() if calls.exists() else [],
                      "func_do_login did not return after a new JWT")
        self.assertIn("auth", calls.read_text().split() if calls.exists() else [],
                      "an expired stored JWT did not trigger a sign-in")

    def test_pelican_generic_crashes_keep_the_jwt(self):
        sandbox = Sandbox(self, "pelican")
        self.make_provider(sandbox)
        jwt = sandbox.state / "jwt"
        jwt.write_text("token")
        code, output = sandbox.run(r"""
NOW=1000
date() { case "$*" in "+%s") echo "$NOW" ;; *) command date "$@" ;; esac; }
func_sleep() { :; }
func_exit_if_stopping() { :; }
func_run_provider() { code=1; }
func_start_provider
""")
        self.assertEqual(code, 1, output)
        self.assertEqual(jwt.read_text(), "token", "a generic crash deleted the stored JWT")


if __name__ == "__main__":
    unittest.main()
