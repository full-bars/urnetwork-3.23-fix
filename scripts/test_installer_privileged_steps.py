#!/usr/bin/env python3
"""Exercise privileged installer helpers with shell stubs."""
import fcntl
import os
from pathlib import Path
import pty
import struct
import subprocess
import sys
import tempfile
import termios
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from installer_testlib import DASH, write_command

INSTALLER = Path(__file__).resolve().parent / "Provider_Install_Linux.sh"


def function(name):
    script = INSTALLER.read_text()
    if name == "ensure_extender_cap":
        start = script.index("ensure_extender_cap ()\n(\n")
        return script[start:script.index("\n)\n", start) + 3]
    marker = name + ("() {\n" if name == "firewall_hint" else " ()\n{\n")
    start = script.index(marker)
    if name == "do_optimize":
        return script[start:script.index("\ndo_session ()\n{\n", start)]
    if name == "install_openrc_units":
        return script[start:script.index("\n# Run a command string as another user", start)]
    if name == "openrc_finalize_root_paths":
        return script[start:script.index("\n# install_openrc_units:", start)]
    return script[start:script.index("\n}\n", start) + 3]


class PrivilegedSteps(unittest.TestCase):
    def test_auto_start_refuses_when_linger_is_off(self):
        harness = r"""
pr_info() { :; }
pr_err() { fmt="$1"; shift; printf "$fmt\n" "$@"; }
id() { echo alice; }
loginctl() { echo no; }
systemctl() { echo "$*" >> "$LOG"; return 1; }
""" + function("toggle_auto_start") + "\ntoggle_auto_start on\n"
        with tempfile.TemporaryDirectory() as tmp:
            log = Path(tmp) / "calls"
            result = subprocess.run([DASH, "-c", harness], env=dict(os.environ, LOG=str(log)), text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("linger is not enabled for alice; run sudo loginctl enable-linger alice before enabling this unit", result.stdout)
            self.assertFalse(log.exists() and "--user enable urnetwork.service" in log.read_text())

    def test_initial_linger_attempt_does_not_prompt(self):
        harness = r"""
FORCE=1
pr_info() { :; }
pr_warn() { :; }
loginctl() { case "$1" in show-user) echo no;; *) echo "$*";; esac; }
""" + function("installer_enable_linger") + "\ninstaller_enable_linger alice install || :\n"
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertIn("--no-ask-password", result.stdout)

    def test_linger_interactive_answers(self):
        for answer in ("y", "n", ""):
            with self.subTest(answer=answer), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "answer").write_text(answer + "\n")
                harness = r"""
linger_tty="$ROOT/answer"
pr_info() { fmt="$1"; shift; printf "$fmt\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\n" "$@"; }
loginctl() { case "$1" in show-user) [ -f "$ROOT/state" ] && echo yes || echo no;; enable-linger) echo user >> "$ROOT/log"; return 1;; esac; }
sudo() { echo "sudo $*" >> "$ROOT/log"; touch "$ROOT/state"; }
""" + function("installer_linger_tty_askable") + function("installer_enable_linger") + function("installer_linger_summary") + "\ninstaller_enable_linger alice install || :; installer_linger_summary alice\n"
                master, slave = pty.openpty()
                try:
                    result = subprocess.run([DASH, "-c", harness], stdin=slave, stdout=slave, stderr=slave, env=dict(os.environ, ROOT=tmp), timeout=10)
                    os.close(slave)
                    slave = -1
                    output = b""
                    while True:
                        try:
                            chunk = os.read(master, 4096)
                        except OSError:
                            break
                        if not chunk:
                            break
                        output += chunk
                finally:
                    if slave >= 0:
                        os.close(slave)
                    os.close(master)
                text = output.decode()
                self.assertEqual(result.returncode, 0, text)
                self.assertIn("Run it now? [y/N]", text)
                log = (root / "log").read_text().splitlines()
                if answer == "y":
                    self.assertEqual(log, ["user", "sudo loginctl enable-linger alice"])
                    self.assertIn("lingering is on for alice", text)
                else:
                    self.assertEqual(log, ["user"])
                    self.assertIn("WARNING: lingering is OFF for alice", text)

    def test_linger_piped_stdin_with_terminal_asks_and_obeys(self):
        for answer, wants_sudo in ((b"y\n", True), (b"n\n", False)):
            with self.subTest(answer=answer.decode().strip()), tempfile.TemporaryDirectory() as tmp:
                rc, out, log = self._run_linger_piped_with_terminal(tmp, answer)
                self.assertIn("Run it now? [y/N]", out)
                if wants_sudo:
                    self.assertEqual(log, ["user", "sudo loginctl enable-linger alice"], out)
                    self.assertIn("lingering is on for alice", out)
                else:
                    self.assertEqual(log, ["user"], out)
                    self.assertIn("WARNING: lingering is OFF for alice", out)

    def test_linger_piped_stdin_without_terminal_never_asks(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            harness = self._linger_stubs() + function("installer_linger_tty_askable") + function("installer_enable_linger") + function("installer_linger_summary") + "\ninstaller_enable_linger alice install || :; installer_linger_summary alice\n"
            result = subprocess.run(
                [DASH, "-c", harness],
                input="y\n",
                text=True,
                capture_output=True,
                preexec_fn=os.setsid,
                env=self._linger_env(tmp),
            )
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertNotIn("Run it now?", result.stdout)
            self.assertEqual((root / "log").read_text().splitlines(), ["user"])
            self.assertIn("WARNING: lingering is OFF for alice", result.stdout)

    def _linger_stubs(self):
        return r"""
pr_info() { fmt="$1"; shift; printf "$fmt\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\n" "$@"; }
loginctl() { case "$1" in show-user) [ -f "$ROOT/state" ] && echo yes || echo no;; enable-linger) echo user >> "$ROOT/log"; return 1;; esac; }
sudo() { echo "sudo $*" >> "$ROOT/log"; touch "$ROOT/state"; }
"""

    def _linger_env(self, tmp):
        env = {k: v for k, v in os.environ.items() if k not in ("FORCE", "URNET_INSTALL_LINGER")}
        env["ROOT"] = tmp
        return env

    def _run_linger_piped_with_terminal(self, tmp, answer: bytes):
        """Runs the lingering fix with piped stdin, a real controlling pty, and
        the answer typed on that pty, which is the curl | sh case."""
        root = Path(tmp)
        master, slave = pty.openpty()
        pipe_r, pipe_w = os.pipe()
        harness = self._linger_stubs() + function("installer_linger_tty_askable") + function("installer_enable_linger") + function("installer_linger_summary") + "\ninstaller_enable_linger alice install || :; installer_linger_summary alice\n"

        def preexec():
            os.setsid()
            fcntl.ioctl(slave, termios.TIOCSCTTY, 0)

        proc = subprocess.Popen(
            [DASH, "-c", harness],
            stdin=pipe_r,
            stdout=slave,
            stderr=slave,
            preexec_fn=preexec,
            close_fds=False,
            env=self._linger_env(tmp),
        )
        os.close(slave)
        os.close(pipe_r)
        os.write(pipe_w, b"piped stdin payload\n")
        os.close(pipe_w)
        os.write(master, answer)
        chunks = []
        while True:
            try:
                data = os.read(master, 1024)
                if not data:
                    break
                chunks.append(data)
            except OSError:
                break
        proc.wait()
        os.close(master)
        out = b"".join(chunks).decode(errors="replace").replace("\r\n", "\n")
        log = (root / "log").read_text().splitlines() if (root / "log").exists() else []
        return proc.returncode, out, log

    def test_linger_current_version_rerun_reports_the_summary(self):
        for state, want, unexpected in (
            ("no", "WARNING: lingering is OFF", "Systemd lingering is on"),
            ("yes", "Systemd lingering is on", "WARNING:"),
        ):
            with self.subTest(state=state):
                harness = '''
has_systemd=1
STATE_ONLY=1
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
loginctl() { case "$1" in show-user) echo "$LINGER_STATE";; *) echo ENABLE_CALLED;; esac; }
sudo() { echo SUDO_CALLED; }
''' + function("installer_linger_summary") + function("installer_linger_final_check") + '\ninstaller_linger_final_check\nexit $?\n'
                result = subprocess.run([DASH, "-c", harness], env=dict(os.environ, LINGER_STATE=state), text=True, capture_output=True)
                # The rerun keeps the exit status it had, and it never prompts,
                # never runs sudo and never changes the setting.
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(want, result.stdout)
                self.assertNotIn(unexpected, result.stdout)
                self.assertNotIn("SUDO_CALLED", result.stdout)
                self.assertNotIn("ENABLE_CALLED", result.stdout)

    def test_linger_final_check_uses_service_account(self):
        harness = """
has_systemd=1
logname() { echo login-user; }
id() { echo service-user; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
loginctl() { echo no; }
""" + function("installer_linger_summary") + function("installer_linger_final_check") + "\ninstaller_linger_final_check\n"
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertIn("lingering is OFF for service-user", result.stdout)
        self.assertNotIn("login-user", result.stdout)

    def test_linger_current_version_rerun_without_loginctl_or_systemd(self):
        harness = '''
has_systemd=1
command() { if [ "$1" = -v ] && [ "$2" = loginctl ]; then return 1; fi; builtin command "$@"; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
''' + function("installer_linger_summary") + function("installer_linger_final_check") + '\ninstaller_linger_final_check\nexit $?\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertEqual(result.returncode, 0)
        self.assertIn("WARNING: lingering is OFF", result.stdout)

        # No systemd means lingering does not apply, so a rerun says nothing.
        harness = '''
has_systemd=0
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
loginctl() { echo no; }
''' + function("installer_linger_summary") + function("installer_linger_final_check") + '\ninstaller_linger_final_check\nexit $?\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertEqual(result.returncode, 0)
        self.assertNotIn("lingering", result.stdout)

    def test_linger_current_version_exits_run_the_check(self):
        lines = INSTALLER.read_text().splitlines()
        calls = [i for i, line in enumerate(lines) if line.strip() == "installer_linger_final_check"]
        self.assertEqual(len(calls), 3, f"expected the check before each of the three no-op exits, found {len(calls)}")
        for i in calls:
            self.assertEqual(lines[i + 1].strip(), "exit 0", f"line {i + 2} does not exit after the check")

    def test_linger_without_sudo_gives_root_command(self):
        harness = r"""
command() { if [ "$1" = -v ] && [ "$2" = sudo ]; then return 1; fi; builtin command "$@"; }
pr_info() { fmt="$1"; shift; printf "$fmt\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\n" "$@"; }
loginctl() { [ "$1" = show-user ] && { echo no; return 0; }; return 1; }
""" + function("installer_enable_linger") + function("installer_linger_summary") + "\ninstaller_enable_linger alice install || :; installer_linger_summary alice\n"
        result = subprocess.run(["bash", "-c", harness], text=True, capture_output=True)
        self.assertIn("Run as root: loginctl enable-linger alice", result.stdout)
        self.assertIn("WARNING: lingering is OFF for alice", result.stdout)
        self.assertNotIn("Run it now?", result.stdout)

    def test_linger_already_enabled_is_not_changed(self):
        harness = """
pr_info() { printf '%s\\n' "$*"; }
pr_warn() { printf '%s\\n' "$*"; }
loginctl() { case "$1" in show-user) printf 'yes\\n';; *) echo ENABLE_CALLED;; esac; }
""" + function("installer_enable_linger") + "\ninstaller_enable_linger alice\n"
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertEqual(result.returncode, 0)
        self.assertNotIn("ENABLE_CALLED", result.stdout)
        self.assertIn("already enabled", result.stdout)

    def test_linger_noninteractive_and_opt_in(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "loginctl").write_text("#!/bin/sh\ncase \"$1\" in show-user) [ -f \"$STATE\" ] && echo yes || echo no;; enable-linger) echo user >> \"$LOG\"; exit 1;; esac\n")
            (root / "sudo").write_text("#!/bin/sh\necho \"$*\" >> \"$LOG\"\n[ \"$1\" = -n ] && touch \"$STATE\"\n")
            for f in root.iterdir(): f.chmod(0o755)
            # The opt-in variable is set only for the opt-in case, so a runner
            # that exports it cannot change the default path.
            env = {k: v for k, v in os.environ.items() if k != "URNET_INSTALL_LINGER"}
            env.update(PATH=tmp + os.pathsep + os.environ["PATH"], LOG=str(root / "log"), STATE=str(root / "state"))
            harness = """FORCE=1
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
""" + function("installer_enable_linger") + function("installer_linger_summary") + "\ninstaller_enable_linger alice install || :; installer_linger_summary alice\n"
            for opt in (False, True):
                env.pop("URNET_INSTALL_LINGER", None)
                if opt: env["URNET_INSTALL_LINGER"] = "sudo"
                result = subprocess.run([DASH, "-c", harness], env=env, text=True, capture_output=True)
                self.assertEqual(result.returncode, 0)
                log = (root / "log").read_text()
                if opt:
                    self.assertIn("-n loginctl enable-linger alice", log)
                    self.assertIn("lingering is on for alice", result.stdout)
                    self.assertNotIn("WARNING:", result.stdout)
                else:
                    self.assertEqual(log.strip(), "user")
                    self.assertIn("WARNING: lingering is OFF for alice", result.stdout)
                    self.assertNotIn("Run it now?", result.stdout)
                (root / "log").unlink()

    def test_linger_user_enable_is_verified(self):
        harness = """state=no
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
loginctl() { case "$1" in show-user) echo "$state";; enable-linger) state=yes;; esac; }
""" + function("installer_enable_linger") + function("installer_linger_summary") + "\ninstaller_enable_linger alice install; installer_linger_summary alice\n"
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertEqual(result.returncode, 0)
        self.assertIn("lingering is on for alice", result.stdout)
        self.assertNotIn("WARNING:", result.stdout)

    def test_linger_missing_loginctl_warns_in_summary(self):
        harness = """command() { [ "$1" != -v ] || [ "$2" != loginctl ]; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
""" + function("installer_enable_linger") + function("installer_linger_summary") + "\ninstaller_enable_linger alice install || :; installer_linger_summary alice\n"
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertIn("install it, then run: sudo loginctl enable-linger alice", result.stdout)
        self.assertIn("WARNING: lingering is OFF for alice", result.stdout)

    def test_optimize_dispatch_preserves_approval_through_sudo(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name, content in {
                "id": "#!/bin/sh\nprintf '1000\\n'\n",
                "sudo": "#!/bin/sh\nprintf 'SUDO:%s\\n' \"$*\"\nexit 73\n",
            }.items():
                stub = root / name
                stub.write_text(content)
                stub.chmod(0o755)
            env = os.environ.copy()
            env["PATH"] = tmp + os.pathsep + env["PATH"]
            for args in (("-y", "optimize"), ("optimize", "-y"),
                         ("--force", "optimize"), ("optimize", "--yes")):
                with self.subTest(args=args):
                    result = subprocess.run([DASH, str(INSTALLER), *args],
                                            env=env, text=True, capture_output=True)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(f"SUDO:-n {INSTALLER} -y optimize", result.stdout)

    def _run_confirm_restart_pty(self, user_input: bytes):
        master, slave = pty.openpty()
        pipe_r, pipe_w = os.pipe()
        harness = '''
FORCE=0
hot_restart_is_enabled() { return 1; }
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
''' + function("confirm_restart") + '\nconfirm_restart test_action\n'

        def preexec():
            os.setsid()
            fcntl.ioctl(slave, termios.TIOCSCTTY, 0)

        proc = subprocess.Popen(
            [DASH, "-c", harness],
            stdin=pipe_r,
            stdout=slave,
            stderr=slave,
            preexec_fn=preexec,
            close_fds=False,
        )
        os.close(slave)
        os.close(pipe_r)
        os.write(pipe_w, b"piped stdin payload\n")
        os.close(pipe_w)

        os.write(master, user_input)
        chunks = []
        while True:
            try:
                data = os.read(master, 1024)
                if not data:
                    break
                chunks.append(data)
            except OSError:
                break
        proc.wait()
        os.close(master)
        output = b"".join(chunks).decode(errors="replace").replace("\r\n", "\n")
        return proc.returncode, output

    def test_restart_confirmation_piped_stdin_with_pty_answers_yes(self):
        rc, out = self._run_confirm_restart_pty(b"y\n")
        self.assertEqual(rc, 0, f"Expected 0 on 'y' response, got {rc}. Output:\n{out}")
        self.assertIn("Are you absolutely sure you want to proceed and restart the provider?", out)
        self.assertNotIn("Cannot ask for restart confirmation without a terminal", out)

    def test_restart_confirmation_piped_stdin_with_pty_answers_no(self):
        rc, out = self._run_confirm_restart_pty(b"n\n")
        self.assertNotEqual(rc, 0)
        self.assertIn("Command aborted. Provider was NOT restarted and your warmup is safe.", out)

    def test_restart_confirmation_refuses_without_controlling_terminal(self):
        cases = [
            ("restart", "pass -y before the subcommand (e.g. urnet-tools -y restart) or after restart (e.g. urnet-tools restart -y) to approve"),
            ("eco", "pass -y before the subcommand (e.g. urnet-tools -y eco) to approve"),
            ("update", "pass --force (e.g. urnet-tools update --force) to approve"),
            ("install", "pass -y (e.g. curl -fSsL https://example.invalid/Provider_Install_Linux.sh | sh -s -- -y) to approve"),
        ]
        for op, want in cases:
            with self.subTest(operation=op):
                harness = f'''
FORCE=0
operation="{op}"
urnet_install_url="https://example.invalid/Provider_Install_Linux.sh"
pr_err() {{ fmt="$1"; shift; printf "$fmt\\n" "$@"; }}
''' + function("confirm_restart") + '\nconfirm_restart test\n'
                result = subprocess.run(
                    [DASH, "-c", harness],
                    preexec_fn=os.setsid,
                    text=True,
                    capture_output=True,
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("without a terminal; rerun interactively or " + want, result.stdout)
                self.assertNotIn("Are you absolutely sure", result.stdout)

    def test_optimizer_non_interactive_sudo_failure_formatting(self):
        for force, want in [(0, "sudo '/test/path/urnet-tools' optimize"), (1, "sudo '/test/path/urnet-tools' -y optimize")]:
            with self.subTest(force=force):
                harness = f'''
FORCE={force}
operation="optimize"
id() {{ if [ "$1" = "-u" ]; then printf '1000\\n'; fi; return 0; }}
sudo() {{ return 1; }}
pr_info() {{ :; }}
pr_err() {{ fmt="$1"; shift; printf "$fmt\\n" "$@"; }}
''' + function("do_optimize") + '\ndo_optimize\n'
                result = subprocess.run(
                    [DASH, "-c", harness, "/test/path/urnet-tools"],
                    text=True,
                    capture_output=True,
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"Non-interactive sudo failed. Run from a terminal: {want}", result.stdout)
                self.assertNotIn("  optimize", result.stdout)

    def test_openrc_rollback_restart_failure_reports_exact_command(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "bin").mkdir(parents=True)
            (root / "bin/urnetwork.old").write_text("old_binary")
            (root / "bin/urnetwork").write_text("broken_new_binary")
            write_command(root / "stubs", "rc-update", "exit 0")
            # both the first start and the rollback start fail
            write_command(root / "stubs", "rc-service", "echo 'rc-service start failed' >&2\nexit 1")
            harness = '''
install_path="$1"; openrc_install_root="$1"; openrc_user=alice; openrc_initd_file="$1/init"
openrc_units_stopped=1
openrc_user_home() { printf '%s\\n' "$install_path"; }
openrc_restore_update_entry() { :; }
openrc_finalize_root_paths() { return 0; }
id() { if [ "$1" = -u ]; then printf '0\\n'; fi; return 0; }
chmod() { return 0; }
ensure_extender_cap() { return 0; }
PATH="$1/stubs:$PATH"
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
''' + function("install_openrc_units") + '\ninstall_openrc_units\n'
            result = subprocess.run(
                [DASH, "-c", harness, "sh", tmp],
                text=True,
                capture_output=True,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Restored previous binary after service restart failure", result.stdout)
            self.assertIn("Failed to restart urnetwork after restoring the previous binary; run: sudo rc-service urnetwork start", result.stdout)
            self.assertEqual((root / "bin/urnetwork").read_text(), "old_binary")

    def test_linger_failure_prints_error_and_recovery(self):
        harness = '''
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
loginctl() { printf 'stub loginctl failure\\n' >&2; return 1; }
sudo() { "$@"; }
''' + function("installer_enable_linger") + '\ninstaller_enable_linger alice\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("stub loginctl failure", result.stderr)
        self.assertIn("sudo loginctl enable-linger alice", result.stdout)
        self.assertIn("STOP when your last login session closes", result.stdout)

    def test_tool_copy_failure_preserves_backup_and_reports_state(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "bin").mkdir()
            (root / "bin/urnet-tools").write_text("old")
            workdir = root / "work"
            workdir.mkdir()
            source = workdir / "download"
            source.write_text("new")
            harness = '''
install_path="$1"
workdir="$1/work"
trap 'rm -rf "$workdir"' EXIT
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
cp() { printf 'copy denied\\n' >&2; return 1; }
''' + function("install_downloaded_tool") + '\ninstall_downloaded_tool "$workdir/download"\nexit $?\n'
            result = subprocess.run([DASH, "-c", harness, "sh", tmp], text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual((root / "bin/urnet-tools.old").read_text(), "old")
            self.assertFalse(workdir.exists(), "Tool copy failure leaked the work directory")
            self.assertIn("copy denied", result.stderr)
            self.assertIn("provider binary is installed", result.stdout)
            self.assertIn("service may be stopped", result.stdout)
            self.assertIn("rerun the installer", result.stdout)

    def test_firewall_queries_expose_failure_and_recovery(self):
        for name, expected in (("firewall-cmd", "sudo firewall-cmd --state"), ("nft", "sudo nft list tables")):
            with self.subTest(name=name):
                with tempfile.TemporaryDirectory() as tmp:
                    stub = Path(tmp) / name
                    stub.write_text("#!/bin/sh\nprintf 'query denied\\n' >&2\nexit 1\n")
                    stub.chmod(0o755)
                    harness = function("firewall_hint") + '\nfirewall_hint 443 tcp\n'
                    result = subprocess.run([DASH, "-c", harness], env={"PATH": tmp}, text=True, capture_output=True)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("query denied", result.stderr)
                    self.assertIn(expected, result.stderr)

    def test_sysctl_config_failure_does_not_claim_success(self):
        harness = '''
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
sysctl() { printf 'failed %s\\n' "$*" >&2; return 1; }
''' + function("installer_apply_sysctl_config") + '\ninstaller_apply_sysctl_config /etc/sysctl.d/99-urnetwork.conf\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("failed -p", result.stderr)
        self.assertIn("failed --system", result.stderr)
        self.assertIn("sudo sysctl -p '/etc/sysctl.d/99-urnetwork.conf'", result.stdout)
        self.assertNotIn("settings applied", result.stdout)

    def test_immediate_sysctls_report_each_failure_and_continue(self):
        harness = '''
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
sysctl() { printf 'denied %s\\n' "$2" >&2; return 1; }
''' + function("installer_apply_immediate_sysctls") + '\ninstaller_apply_immediate_sysctls\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertEqual(result.returncode, 0)
        for setting in ("fs.inotify.max_user_watches=524288", "fs.inotify.max_user_instances=512", "fs.file-max=2097152"):
            self.assertIn("sudo sysctl -w " + setting, result.stdout)
            self.assertIn("denied " + setting, result.stderr)

    def test_openrc_security_failure_prevents_service_install(self):
        for root_mode in (True, False):
            with self.subTest(root=root_mode), tempfile.TemporaryDirectory() as tmp:
                harness = '''
install_path="$1"; openrc_install_root="$1"; openrc_user=alice; openrc_initd_file="$1/init"
openrc_user_home() { printf '%s\\n' "$install_path"; }
openrc_restore_update_entry() { :; }
openrc_finalize_root_paths() { printf 'security denied\\n' >&2; return 1; }
id() { if [ "$1" = -u ]; then printf '%s\\n' "$ROOT_ID"; fi; return 0; }
chmod() { :; }
sudo() { if [ "$1" = -n ]; then return 0; fi; printf 'unexpected sudo %s\\n' "$*" >&2; return 1; }
cp() { printf 'unexpected install\\n' >&2; return 1; }
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
''' + function("install_openrc_units") + '\ninstall_openrc_units\n'
                result = subprocess.run([DASH, "-c", harness, "sh", tmp],
                                        env={"ROOT_ID": "0" if root_mode else "1000"},
                                        text=True, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("security denied", result.stderr)
                self.assertNotIn("unexpected", result.stderr)
                self.assertIn("service may be stopped", result.stdout)
                want = "rc-service urnetwork start" if root_mode else "sudo rc-service urnetwork start"
                self.assertIn("start the service with: " + want, result.stdout)

    def _run_stop_openrc_units(self, tmp, home):
        harness = '''
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
openrc_service_running() { return 0; }
openrc_user_home() { printf '%s\\n' "$HOME_DIR"; }
openrc_pause_update_entry() { :; }
confirm_restart() { printf 'CONFIRM_CALLED\\n'; return 0; }
id() { if [ "$1" = "-u" ]; then printf '0\\n'; else return 0; fi; }
operation="install"
FORCE=1
openrc_units_stopped=0
''' + function("openrc_state_symlink_refused") + function("stop_openrc_units") + '\nstop_openrc_units\n'
        write_command(Path(tmp) / "stubs", "rc-service", "echo \"RC_SERVICE_CALLED $*\"")
        env = dict(os.environ, HOME_DIR=str(home), PATH="%s/stubs%s%s" % (tmp, os.pathsep, os.environ["PATH"]))
        return subprocess.run([DASH, "-c", harness], env=env,
                              text=True, capture_output=True)

    def test_openrc_stop_refuses_unsafe_state_symlink_before_stopping(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            home = root / "home"
            home.mkdir()
            victim = root / "victim"
            victim.mkdir()
            (home / ".urnetwork").symlink_to(victim)
            result = self._run_stop_openrc_units(tmp, home)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("refusing to change ownership through it", result.stdout)
            self.assertIn("re-run the installer", result.stdout)
            self.assertNotIn("chown the target yourself", result.stdout)
            self.assertNotIn("RC_SERVICE_CALLED", result.stdout)
            self.assertNotIn("CONFIRM_CALLED", result.stdout)

    def test_openrc_stop_allows_inhome_state_symlink(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            home = root / "home"
            (home / "statedata").mkdir(parents=True)
            (home / ".urnetwork").symlink_to(home / "statedata")
            result = self._run_stop_openrc_units(tmp, home)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertIn("RC_SERVICE_CALLED urnetwork stop", result.stdout)
            self.assertNotIn("refusing to change ownership through it", result.stdout)

    def test_openrc_security_operations_fail_closed(self):
        for failed_step in ("find", "chown", "chmod"):
            with self.subTest(step=failed_step):
                harness = '''
install_path=/stub; openrc_home=/stub; openrc_user=alice
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
find() { [ "$FAIL" != find ]; }
chown() { [ "$FAIL" != chown ]; }
chmod() { [ "$FAIL" != chmod ]; }
mkdir() { :; }; touch() { :; }; tee() { :; }
openrc_stage_root_owned_tool() { :; }
pr_info() { :; }; pr_warn() { :; }
''' + 'openrc_own_state_dir() { :; }\n' + function("openrc_state_symlink_refused") + function("openrc_finalize_root_paths") + '\nopenrc_finalize_root_paths\n'
                result = subprocess.run([DASH, "-c", harness], env={"FAIL": failed_step}, text=True, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("sudo " + failed_step, result.stdout)

    def test_openrc_state_owner_change_stays_inside_the_home(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            home = root / "home"
            for path in (home / ".urnetwork", home / "disk/state", root / "victim", root / "home2", root / "bin"):
                path.mkdir(parents=True)
            (home / "moved").symlink_to(home / "disk/state")
            (home / "planted").symlink_to(root / "victim")
            (home / "planted2").symlink_to(root / "home2")
            (root / "homelink").symlink_to(home)
            stub = root / "bin/chown"
            stub.write_text('#!/bin/sh\necho "$* in $(pwd -P)"\n')
            stub.chmod(0o755)
            env = {"PATH": f"{root}/bin:/usr/bin:/bin"}

            def own(where, state):
                script = function("openrc_own_state_dir") + '\nopenrc_own_state_dir "$@"\n'
                return subprocess.run([DASH, "-c", script, "sh", "alice", str(where), str(state)],
                                      env=env, text=True, capture_output=True)

            real = home.resolve()
            for where, state, target in ((home, home / ".urnetwork", real / ".urnetwork"),
                                         (home, home / "moved", real / "disk/state"),
                                         (root / "homelink", root / "homelink/.urnetwork", real / ".urnetwork")):
                result = own(where, state)
                self.assertEqual((result.returncode, result.stdout), (0, f"-h alice . in {target}\n"), result.stderr)
            for state in (home / "planted", home / "planted2", home, home / "missing", Path("/etc")):
                result = own(home, state)
                self.assertNotEqual(result.returncode, 0, state)
                self.assertEqual(result.stdout, "", state)

    def test_openrc_staging_chown_failure_never_reports_success(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "bin").mkdir()
            (root / "bin/urnet-tools").write_text("stub")
            harness = '''
install_path="$1"; openrc_root_tool_dir="$1/stage"; openrc_root_tool_path="$1/stage/urnet-tools"
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
id() { printf '0\\n'; }
mkdir() { :; }
chown() { printf 'chown denied\\n' >&2; return 1; }
cp() { printf 'unexpected copy\\n' >&2; return 1; }
''' + function("openrc_stage_root_owned_tool") + '\nopenrc_stage_root_owned_tool\n'
            result = subprocess.run([DASH, "-c", harness, "sh", tmp], text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("chown denied", result.stderr)
            self.assertNotIn("unexpected copy", result.stderr)
            self.assertIn("sudo chown root:root", result.stdout)

    def test_openrc_log_chown_failure_prints_recovery(self):
        harness = '''
install_path=/stub; openrc_home=/stub; openrc_user=alice
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_info() { printf "$@\\n"; }
find() { :; }; mkdir() { :; }; chmod() { :; }; touch() { :; }; tee() { :; }
chown() { case "$*" in *urnetwork.log*) printf 'log denied\\n' >&2; return 1 ;; esac; }
openrc_stage_root_owned_tool() { return 1; }
''' + 'openrc_own_state_dir() { :; }\n' + function("openrc_state_symlink_refused") + function("openrc_finalize_root_paths") + '\nopenrc_finalize_root_paths\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertIn("log denied", result.stderr)
        self.assertIn("sudo chown 'alice' /var/log/urnetwork.log /var/log/urnetwork.err", result.stdout)
        self.assertNotIn("Staged the auto-update tool", result.stdout)

    def test_openrc_install_dir_chmod_0755_failure(self):
        harness = '''
install_path=/stub; openrc_home=/stub; openrc_user=alice
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
find() { return 0; }
chown() { return 0; }
chmod() {
    if [ "$1" = "0755" ]; then
        printf 'chmod 0755 denied\\n' >&2
        return 1
    fi
    return 0
}
mkdir() { :; }; touch() { :; }; tee() { :; }
openrc_stage_root_owned_tool() { :; }
pr_info() { :; }; pr_warn() { :; }
''' + 'openrc_own_state_dir() { :; }\n' + function("openrc_state_symlink_refused") + function("openrc_finalize_root_paths") + '\nopenrc_finalize_root_paths\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Could not set install directory mode; retry: sudo chmod 0755 '/stub'", result.stdout)
        self.assertIn("chmod 0755 denied", result.stderr)

    def test_openrc_install_dir_chmod_0755_executed(self):
        with tempfile.TemporaryDirectory() as tmp:
            chmod_log = Path(tmp) / "chmod.log"
            harness = f'''
install_path=/stub_install; openrc_home=/stub_home; openrc_user=alice
pr_err() {{ fmt="$1"; shift; printf "$fmt\\n" "$@"; }}
find() {{ return 0; }}
chown() {{ return 0; }}
chmod() {{
    printf '%s\\n' "$*" >> "{chmod_log}"
    return 0
}}
mkdir() {{ :; }}; touch() {{ :; }}; tee() {{ :; }}
openrc_stage_root_owned_tool() {{ :; }}
pr_info() {{ :; }}; pr_warn() {{ :; }}
''' + 'openrc_own_state_dir() { :; }\n' + function("openrc_state_symlink_refused") + function("openrc_finalize_root_paths") + '\nopenrc_finalize_root_paths\n'
            result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
            self.assertEqual(result.returncode, 0)
            calls = chmod_log.read_text().splitlines()
            self.assertIn("0755 /stub_install", calls)

    def test_openrc_log_touch_failure_fails_closed(self):
        harness = '''
install_path=/stub; openrc_home=/stub; openrc_user=alice
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
find() { return 0; }
chown() { return 0; }
chmod() { return 0; }
mkdir() { return 0; }
touch() {
    printf 'touch denied\\n' >&2
    return 1
}
tee() { :; }
openrc_stage_root_owned_tool() { :; }
pr_info() { :; }; pr_warn() { :; }
''' + 'openrc_own_state_dir() { :; }\n' + function("openrc_state_symlink_refused") + function("openrc_finalize_root_paths") + '\nopenrc_finalize_root_paths\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Could not create /var/log/urnetwork.log; run: sudo touch '/var/log/urnetwork.log'", result.stdout)
        self.assertIn("touch denied", result.stderr)

    def test_openrc_log_touch_and_chmod_executed(self):
        with tempfile.TemporaryDirectory() as tmp:
            touch_log = Path(tmp) / "touch.log"
            chmod_log = Path(tmp) / "chmod.log"
            harness = f'''
install_path=/stub; openrc_home=/stub; openrc_user=alice
pr_err() {{ fmt="$1"; shift; printf "$fmt\\n" "$@"; }}
find() {{ return 0; }}
chown() {{ return 0; }}
chmod() {{
    printf '%s\\n' "$*" >> "{chmod_log}"
    return 0
}}
mkdir() {{ return 0; }}
touch() {{
    printf '%s\\n' "$*" >> "{touch_log}"
    return 0
}}
tee() {{ :; }}
openrc_stage_root_owned_tool() {{ :; }}
pr_info() {{ :; }}; pr_warn() {{ :; }}
''' + 'openrc_own_state_dir() { :; }\n' + function("openrc_state_symlink_refused") + function("openrc_finalize_root_paths") + '\nopenrc_finalize_root_paths\n'
            result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
            self.assertEqual(result.returncode, 0)
            touches = touch_log.read_text().splitlines()
            self.assertIn("/var/log/urnetwork.log", touches)
            self.assertIn("/var/log/urnetwork.err", touches)
            chmods = chmod_log.read_text().splitlines()
            self.assertIn("0644 /var/log/urnetwork.log /var/log/urnetwork.err", chmods)

    def test_openrc_log_chmod_failure_fails_closed(self):
        harness = '''
install_path=/stub; openrc_home=/stub; openrc_user=alice
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
find() { return 0; }
chown() { return 0; }
mkdir() { return 0; }
touch() { return 0; }
chmod() {
    case "$*" in
        *0644*urnetwork.log*)
            printf 'chmod log denied\\n' >&2
            return 1
            ;;
    esac
    return 0
}
tee() { :; }
openrc_stage_root_owned_tool() { :; }
pr_info() { :; }; pr_warn() { :; }
''' + 'openrc_own_state_dir() { :; }\n' + function("openrc_state_symlink_refused") + function("openrc_finalize_root_paths") + '\nopenrc_finalize_root_paths\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Could not set log modes; run: sudo chmod 0644 /var/log/urnetwork.log /var/log/urnetwork.err", result.stdout)
        self.assertIn("chmod log denied", result.stderr)

    def test_linger_success_is_verified(self):
        harness = '''
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
loginctl() { [ "$1" != show-user ] || printf "yes\\n"; }
''' + function("installer_enable_linger") + '\ninstaller_enable_linger alice\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertEqual(result.returncode, 0)
        self.assertIn("already enabled", result.stdout)

    def _sandboxed_optimizer(self, tmp, openrc=False):
        """do_optimize with every host path it uses moved into tmp, and the
        environment to run it in. A harness may override a stub with a function."""
        host = Path(tmp) / "host"
        for directory in ("bin", "netfilter", "sysctl.d", "init.d"):
            (host / directory).mkdir(parents=True, exist_ok=True)
        (host / "os-release").write_text("ID=debian\n")
        if openrc:
            (host / "init.d/urnetwork").touch()

        pkg_log = Path(tmp) / "pkg_mgr.log"
        for name in ("pacman", "apt-get", "dnf", "apk", "zypper"):
            write_command(host / "bin", name, "printf '%%s %%s\\n' %s \"$*\" >> '%s'" % (name, pkg_log))
        # jq is present, so the optimizer has no dependency to install
        write_command(host / "bin", "jq", "exit 0")
        write_command(host / "bin", "sysctl", "exit 0")
        write_command(host / "bin", "rc-service", '[ "${RC_SERVICE_OK:-1}" = "1" ]')

        optimize = function("do_optimize")
        for real, fake in (
            ("/.dockerenv", "dockerenv"),
            ("/proc/1/environ", "environ"),
            ("/proc/sys/net/netfilter", "netfilter"),
            ("/etc/os-release", "os-release"),
            ("/etc/init.d/urnetwork", "init.d/urnetwork"),
            ("/etc/conf.d", "conf.d"),
            ("/etc/systemd/zram-generator.conf", "zram-generator.conf"),
            ("/etc/default/zramswap", "zramswap"),
            ("/tmp/.io-test-optimize", "io-test"),
        ):
            self.assertIn(real, optimize)
            optimize = optimize.replace(real, str(host / fake))
        env = {
            "PATH": str(host / "bin") + os.pathsep + os.environ["PATH"],
            "MODULES_LOAD_DIR": tmp + "/modules",
            "SYSCTL_CONF": tmp + "/sysctl.conf",
            "SYSCTL_DIRS": str(host / "sysctl.d"),
            "SYSCTL_ADMIN_DIRS": str(host / "sysctl.d"),
            "SYSCTL_ETC_CONF": str(host / "sysctl.conf"),
            "OPENRC_CONF_DIR": tmp + "/conf.d",
        }
        return optimize, env

    def _run_optimize_harness(self, tmp, env_vars=None):
        if env_vars is None:
            env_vars = {}
        stub_bin = Path(tmp) / "stub_bin"
        stub_bin.mkdir(exist_ok=True)
        optimize, host_env = self._sandboxed_optimizer(tmp, openrc=env_vars.get("HAS_OPENRC") == "1")

        getent_stub = stub_bin / "getent"
        getent_stub.write_text(f'''#!/bin/sh
user="${{2:-alice}}"
printf '%s:x:1000:1000::{tmp}:/bin/sh\\n' "$user"
''')
        getent_stub.chmod(0o755)

        logname_stub = stub_bin / "logname"
        logname_stub.write_text('''#!/bin/sh
printf 'alice\n'
''')
        logname_stub.chmod(0o755)

        opt_args = env_vars.get("OPTIMIZE_ARGS", "-y")
        harness = '''
TEST_HOME="$1"
actual_user=alice; actual_home="$1"; SUDO_USER=alice
has_openrc=${HAS_OPENRC:-0}; has_systemd=${HAS_SYSTEMD:-1}; is_container=0
id() { if [ "${1:-}" = "-u" ]; then printf "0\\n"; else printf "alice\\n"; fi; }
pr_info() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_warn() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_err() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
confirm_restart() { actual_user=alice; actual_home="$TEST_HOME"; }
installer_apply_immediate_sysctls() { actual_user=alice; actual_home="$TEST_HOME"; }
detect_mem_limit_mib() { printf "1024\\n"; }
modprobe() { return 0; }
swapon() { if [ "${ZRAM_OK:-1}" = "1" ]; then printf "/dev/zram0 partition\\n"; fi; }
setup_zram_manual() { return 1; }
installer_apply_sysctl_config() { if [ "${SYSCTL_OK:-1}" = "1" ]; then return 0; else return 1; fi; }
systemctl() { return 0; }
installer_enable_linger() { if [ "${LINGER_OK:-1}" = "1" ]; then return 0; else return 1; fi; }
dd() { printf "100 MB/s\\n"; }
sudo() { return 0; }
chown() { return 0; }
mkdir -p "$actual_home/.config/systemd/user/urnetwork.service.d"
''' + optimize + f'\ndo_optimize {opt_args}\n'
        env = dict(host_env, HOME=tmp, TEST_HOME=tmp,
                   PATH=str(stub_bin) + os.pathsep + host_env["PATH"])
        env.update(env_vars)
        return subprocess.run([DASH, "-c", harness, "sh", tmp], env=env, text=True, capture_output=True)

    def test_optimizer_reports_partial_success_and_retry_on_sysctl_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self._run_optimize_harness(tmp, {"SYSCTL_OK": "0", "ZRAM_OK": "1"})
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Optimization completed with partial success", result.stdout)
            self.assertIn("Persistent sysctl", result.stdout)
            self.assertIn("sudo sysctl -p", result.stdout)
            self.assertNotIn("Optimization applied successfully.", result.stdout)

    def test_optimizer_reports_partial_success_and_retry_on_zram_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self._run_optimize_harness(tmp, {"SYSCTL_OK": "1", "ZRAM_OK": "0"})
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Optimization completed with partial success", result.stdout)
            self.assertIn("ZRAM auto-enable", result.stdout)
            self.assertIn("sudo systemctl restart zramswap", result.stdout)
            self.assertNotIn("Optimization applied successfully.", result.stdout)

    def test_optimizer_reports_success_when_all_succeed(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self._run_optimize_harness(tmp, {"SYSCTL_OK": "1", "ZRAM_OK": "1"})
            self.assertEqual(result.returncode, 0)
            self.assertIn("Optimization applied successfully.", result.stdout)
            self.assertNotIn("Optimization completed with partial success", result.stdout)
            # the Debian os-release fixture must reach the Debian ZRAM setup
            zramswap = (Path(tmp) / "host" / "zramswap").read_text()
            self.assertIn("ZRAM_SIZE=", zramswap)
            self.assertIn("ZRAM_ALGORITHM=zstd", zramswap)
            pkg_log_lines = (Path(tmp) / "pkg_mgr.log").read_text().splitlines()
            self.assertIn("apt-get update", pkg_log_lines)
            self.assertIn("apt-get install -y zram-tools", pkg_log_lines)

    def test_optimizer_reports_failure_on_linger_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self._run_optimize_harness(tmp, {"SYSCTL_OK": "1", "ZRAM_OK": "1", "LINGER_OK": "0"})
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Optimization completed with partial success", result.stdout)
            self.assertIn("Systemd lingering (alice)", result.stdout)
            self.assertIn("sudo loginctl enable-linger 'alice'", result.stdout)
            self.assertNotIn("Optimization applied successfully.", result.stdout)

    def test_optimizer_reports_failure_on_openrc_restart_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self._run_optimize_harness(tmp, {"HAS_OPENRC": "1", "RC_SERVICE_OK": "0"})
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Optimization completed with partial success", result.stdout)
            self.assertIn("Service restart (OpenRC)", result.stdout)
            self.assertIn("sudo rc-service urnetwork restart", result.stdout)
            self.assertNotIn("Optimization applied successfully.", result.stdout)

    def test_optimizer_reports_success_on_openrc_when_restart_succeeds(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self._run_optimize_harness(tmp, {"HAS_OPENRC": "1", "RC_SERVICE_OK": "1"})
            self.assertEqual(result.returncode, 0)
            self.assertIn("Optimization applied successfully.", result.stdout)
            self.assertIn("Service restarted with the new limits.", result.stdout)

    def test_optimizer_harness_safety_and_hygiene(self):
        with tempfile.TemporaryDirectory() as tmp:
            sentinel_files = [
                Path("/etc/systemd/zram-generator.conf"),
                Path("/etc/default/zramswap"),
                Path("/etc/modules-load.d/urnetwork.conf"),
                Path("/etc/sysctl.d/99-urnetwork.conf"),
            ]
            before_mtimes = {p: p.stat().st_mtime for p in sentinel_files if p.exists()}
            before_exists = {p: p.exists() for p in sentinel_files}

            result = self._run_optimize_harness(
                tmp,
                {"SYSCTL_OK": "1", "ZRAM_OK": "1", "OPTIMIZE_ARGS": ""}
            )
            self.assertEqual(result.returncode, 0, f"Harness failed:\nstdout:\n{result.stdout}\nstderr:\n{result.stderr}")
            self.assertIn("Optimization applied successfully.", result.stdout)

            # Assert no package manager was called with a mutating verb
            pkg_log = Path(tmp) / "pkg_mgr.log"
            mutating_verbs = {"install", "update", "upgrade", "remove", "purge", "-S", "-Sy", "-Syu", "-R", "add", "del"}
            if pkg_log.exists():
                for line in pkg_log.read_text().splitlines():
                    tokens = set(line.split())
                    intersect = tokens.intersection(mutating_verbs)
                    self.assertFalse(intersect, f"Mutating verb {intersect} called on package manager stub: {line}")

            # Assert no sentinel files outside temp dir were created or modified
            for p in sentinel_files:
                self.assertEqual(p.exists(), before_exists[p], f"File outside temp dir was created/deleted: {p}")
                if p.exists():
                    self.assertEqual(p.stat().st_mtime, before_mtimes[p], f"File outside temp dir was modified: {p}")

            # Assert home directory used was inside the temporary directory
            self.assertTrue((Path(tmp) / ".config").exists(), "Expected .config directory inside temp HOME")

    def test_optimizer_reports_failure_on_active_service_restart_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            optimize, host_env = self._sandboxed_optimizer(tmp)
            harness = '''
FORCE=1
actual_user=alice; actual_home="$1"; SUDO_USER=alice
has_openrc=0; has_systemd=1; is_container=0
id() { if [ "${1:-}" = "-u" ]; then printf "0\\n"; else printf "alice\\n"; fi; }
pr_info() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_warn() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_err() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
confirm_restart() { :; }
installer_apply_immediate_sysctls() { :; }
detect_mem_limit_mib() { printf "1024\\n"; }
modprobe() { return 0; }
swapon() { printf "/dev/zram0 partition\\n"; }
setup_zram_manual() { return 1; }
installer_apply_sysctl_config() { return 0; }
installer_enable_linger() { return 0; }
dd() { printf "100 MB/s\\n"; }
getent() { printf "alice:x:1000:1000::%s:/bin/sh\\n" "$actual_home"; }
logname() { printf "alice\\n"; }
sudo() {
    while [ $# -gt 0 ]; do
        case "$1" in
            -u) shift 2 ;;
            *=* ) shift ;;
            *) break ;;
        esac
    done
    "$@"
}
systemctl() {
    case "$*" in
        *"is-active"*) return 0 ;;
        *"restart"*) printf 'Failed to restart urnetwork.service: unit failed\\n' >&2; return 1 ;;
        *) return 0 ;;
    esac
}
''' + optimize + '\ndo_optimize -y\n'
            env = {
                **host_env,
            }
            res = subprocess.run([DASH, "-c", harness, "sh", tmp], env=env, text=True, capture_output=True)
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("Optimization completed with partial success", res.stdout)
            self.assertIn("Service restart (systemd)", res.stdout)
            self.assertIn("systemctl --user restart urnetwork.service", res.stdout)
            self.assertNotIn("Optimization applied successfully.", res.stdout)

    def test_optimizer_reports_failure_on_immediate_sysctl_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            optimize, host_env = self._sandboxed_optimizer(tmp)
            harness = '''
FORCE=1
actual_user=alice; actual_home="$1"; SUDO_USER=alice
has_openrc=0; has_systemd=1; is_container=0
id() { if [ "${1:-}" = "-u" ]; then printf "0\\n"; else printf "alice\\n"; fi; }
pr_info() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_warn() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_err() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
confirm_restart() { :; }
detect_mem_limit_mib() { printf "1024\\n"; }
modprobe() { return 0; }
swapon() { printf "/dev/zram0 partition\\n"; }
setup_zram_manual() { return 1; }
installer_apply_sysctl_config() { return 0; }
installer_enable_linger() { return 0; }
dd() { printf "100 MB/s\\n"; }
getent() { printf "alice:x:1000:1000::%s:/bin/sh\\n" "$actual_home"; }
logname() { printf "alice\\n"; }
sudo() { return 0; }
systemctl() { return 0; }
sysctl() {
    if [ "$1" = "-w" ]; then
        printf 'sysctl denied %s\\n' "$2" >&2
        return 1
    fi
    return 0
}
''' + function("installer_apply_immediate_sysctls") + optimize + '\ndo_optimize -y\n'
            env = {
                **host_env,
            }
            res = subprocess.run([DASH, "-c", harness, "sh", tmp], env=env, text=True, capture_output=True)
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("Optimization completed with partial success", res.stdout)
            self.assertIn("Immediate kernel setting", res.stdout)
            self.assertIn("sudo sysctl -w", res.stdout)
            self.assertNotIn("Optimization applied successfully.", res.stdout)

    def test_optimizer_reports_failure_on_dropin_write_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            optimize, host_env = self._sandboxed_optimizer(tmp)
            harness = '''
FORCE=1
actual_user=alice; actual_home="$1"; SUDO_USER=alice
has_openrc=0; has_systemd=1; is_container=0
id() { if [ "${1:-}" = "-u" ]; then printf "0\\n"; else printf "alice\\n"; fi; }
pr_info() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_warn() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_err() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
confirm_restart() { :; }
installer_apply_immediate_sysctls() { :; }
detect_mem_limit_mib() { printf "1024\\n"; }
modprobe() { return 0; }
swapon() { printf "/dev/zram0 partition\\n"; }
setup_zram_manual() { return 1; }
installer_apply_sysctl_config() { return 0; }
installer_enable_linger() { return 0; }
dd() { printf "100 MB/s\\n"; }
getent() { printf "alice:x:1000:1000::%s:/bin/sh\\n" "$actual_home"; }
logname() { printf "alice\\n"; }
sudo() { return 0; }
systemctl() { return 0; }
chown() {
    case "$*" in
        *"override.conf"*) printf 'chown: operation not permitted\\n' >&2; return 1 ;;
        *) return 0 ;;
    esac
}
''' + optimize + '\ndo_optimize -y\n'
            env = {
                **host_env,
            }
            res = subprocess.run([DASH, "-c", harness, "sh", tmp], env=env, text=True, capture_output=True)
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("Optimization completed with partial success", res.stdout)
            self.assertIn("File descriptor limit", res.stdout)
            self.assertIn("sudo chown", res.stdout)
            self.assertNotIn("Optimization applied successfully.", res.stdout)

    def test_ensure_extender_cap_failure_exposes_error(self):
        harness = '''
uname() { printf 'Linux\n'; }
awk() { case "$*" in *CapBnd*) return 0 ;; *) return 1 ;; esac; }
getcap() { return 0; }
setcap() { printf 'setcap: Operation not permitted\n' >&2; return 1; }
''' + function("ensure_extender_cap") + '\nensure_extender_cap /opt/urnetwork/bin/urnetwork\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertIn("WARNING: setcap failed: setcap: Operation not permitted", result.stderr)
        self.assertIn("WARNING: extender capability missing or unverified", result.stderr)

    def test_openrc_state_dir_mkdir_failure_fails_closed(self):
        harness = '''
install_path=/stub; openrc_home=/stub; openrc_user=alice
pr_warn() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_err() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
pr_info() { fmt="$1"; shift; printf "$fmt\\n" "$@"; }
find() { :; }; chown() { :; }; chmod() { :; }; touch() { :; }; tee() { :; }
mkdir() { case "$*" in */stub/.urnetwork*) printf 'mkdir denied\n' >&2; return 1 ;; esac; }
''' + 'openrc_own_state_dir() { :; }\n' + function("openrc_state_symlink_refused") + function("openrc_finalize_root_paths") + '\nopenrc_finalize_root_paths\n'
        result = subprocess.run([DASH, "-c", harness], text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("mkdir denied", result.stderr)
        self.assertIn("Could not create state directory", result.stdout)

    def test_optimizer_updates_the_system_unit_dropin_when_its_unit_is_ours(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            sysdir = root / "etc/systemd/system"
            sysdir.mkdir(parents=True)
            (sysdir / "urnetwork.service").write_text(
                "# Installed by urnet-tools --system. Remove with: urnet-tools uninstall\n"
                "[Service]\nUser=alice\n"
            )
            optimize, host_env = self._sandboxed_optimizer(tmp)
            harness = '''
FORCE=1
actual_user=alice; SUDO_USER=alice
has_openrc=0; has_systemd=1; is_container=0
system_unit_dir="$ROOT/etc/systemd/system"
system_service_file="$system_unit_dir/urnetwork.service"
system_unit_marker="# Installed by urnet-tools --system"
id() { case "${1:-}" in -u) printf "0\\n" ;; -un) printf "root\\n" ;; esac; }
pr_info() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_warn() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
pr_err() { if [ $# -eq 1 ]; then printf "%s\\n" "$1"; else fmt="$1"; shift; printf "$fmt\\n" "$@"; fi; }
confirm_restart() { :; }
installer_apply_immediate_sysctls() { :; }
detect_mem_limit_mib() { printf "1024\\n"; }
modprobe() { return 0; }
swapon() { printf "/dev/zram0 partition\\n"; }
setup_zram_manual() { return 1; }
installer_apply_sysctl_config() { return 0; }
installer_enable_linger() { return 0; }
dd() { printf "100 MB/s\\n"; }
getent() { printf "alice:x:1000:1000::%s:/bin/sh\\n" "$ROOT/home"; }
logname() { printf "alice\\n"; }
sudo() { printf "%s\\n" "$*" >> "$ROOT/sudo-calls"; "$@"; }
chown() { printf "%s\\n" "$*" >> "$ROOT/chown-calls"; }
modprobe() { case "$*" in *"-n"*"zram"*) return 1 ;; esac; return 0; }
systemctl() {
    printf "%s\\n" "$*" >> "$ROOT/calls"
    case "$*" in
        *"--user is-active"*) return 3 ;;
        *"is-active"*) return 0 ;;
    esac
    return 0
}
mkdir -p "$ROOT/home"
''' + function("system_unit_ours") + function("as_root") + optimize + '\ndo_optimize -y\n'
            env = {
                **host_env,
                "ROOT": tmp,
            }
            res = subprocess.run([DASH, "-c", harness, "sh", tmp], env=env, text=True, capture_output=True)
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            dropin = sysdir / "urnetwork.service.d/override.conf"
            self.assertTrue(dropin.exists(), res.stdout + res.stderr)
            text = dropin.read_text()
            self.assertIn("[Service]", text)
            self.assertIn("LimitNOFILE=1048576", text)
            self.assertFalse((root / "home/.config/systemd/user/urnetwork.service.d/override.conf").exists())
            self.assertIn("Service restarted with the new limits.", res.stdout)
            self.assertNotIn("Service not running", res.stdout)
            logged = (root / "calls").read_text().splitlines()
            self.assertIn("daemon-reload", logged)
            self.assertIn("restart urnetwork.service", logged)
            self.assertFalse([c for c in logged if c.startswith("--user ")], logged)
            chown_log = root / "chown-calls"
            if chown_log.exists():
                self.assertNotIn("override.conf", chown_log.read_text())

    def _run_logo(self, columns, force=False, use_tty=True):
        env = os.environ.copy()
        env["COLUMNS"] = columns
        env["FORCE"] = "1" if force else "0"
        script = '\n'.join((function("install_logo"),
                           function("install_logo_columns"),
                           "install_logo"))
        if not use_tty:
            result = subprocess.run([DASH, "-c", script], env=env, text=True,
                                    capture_output=True)
            return result.stdout
        master, slave = pty.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 40, int(columns), 0, 0))
        proc = subprocess.Popen([DASH, "-c", script], stdout=slave, stderr=slave,
                                stdin=subprocess.DEVNULL, env=env)
        os.close(slave)
        chunks = []
        while True:
            try:
                data = os.read(master, 4096)
                if not data:
                    break
                chunks.append(data)
            except OSError:
                break
        proc.wait()
        os.close(master)
        return b"".join(chunks).decode(errors="replace").replace("\r\n", "\n")

    def test_logo_printed_on_a_wide_terminal(self):
        out = self._run_logo("120")
        self.assertIn("\u2597\u259f\u2588\u2588\u2588\u2584", out)
        self.assertNotIn("\x1b[", out, "the wordmark carries no color codes")
        rows = [line for line in out.splitlines() if line.strip()]
        self.assertEqual(len(rows), 6, f"wordmark rows: {rows}")

    def test_logo_hidden_below_its_width(self):
        out = self._run_logo("81")
        self.assertNotIn("\u2588", out)

    def test_logo_hidden_when_unattended(self):
        out = self._run_logo("120", force=True)
        self.assertNotIn("\u2588", out)

    def test_logo_hidden_when_output_is_piped(self):
        out = self._run_logo("120", use_tty=False)
        self.assertNotIn("\u2588", out)


if __name__ == "__main__":
    unittest.main()
