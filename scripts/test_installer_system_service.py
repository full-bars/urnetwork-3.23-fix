#!/usr/bin/env python3
"""Check the installer's --system service: the unit text and the install steps.

Nothing here touches a real systemd. systemctl, sudo, id and hostname are shell
functions, the unit directory is a temp directory, and the install path is a
temp path.
"""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from installer_testlib import DASH, write_command

INSTALLER = Path(__file__).resolve().parent / "Provider_Install_Linux.sh"
SHELL = DASH
SCRIPT = INSTALLER.read_text()


def function(name):
    start = SCRIPT.find(name + " ()\n{\n")
    if start < 0:
        return ""
    return SCRIPT[start:SCRIPT.index("\n}\n", start) + 3]


FUNCTIONS = "\n".join(
    function(n)
    for n in (
        "system_request_file",
        "system_unit_ours",
        "system_unit_foreign",
        "want_system_service",
        "root_systemctl",
        "tool_supports_requests",
        "drop_system_service_for_old_tool",
        "system_main_pid",
        "system_wait",
        "system_rollback",
        "warn_dropped_dropins",
        "system_install",
        "restore_system_binary",
        "restore_user_service",
        "install_interrupted",
        "as_root",
        "render_system_service",
        "render_system_request_path",
        "render_system_request_service",
        "system_service_request",
        "system_service_restart",
        "setup_system_service",
    )
)

# stubs shared by every test: a fake alice, a fake sudo and a logging systemctl
PRELUDE = r'''
id() {
    case "$1" in
        -un) echo alice ;;
        -u) echo 1000 ;;
    esac
}
hostname() { echo testhost; }
sudo() { "$@"; }
loginctl() {
    printf '%s\n' "$*" >> "$ROOT/loginctl-calls"
    case "$1" in show-user) echo no ;; esac
}
systemctl() {
    printf '%s\n' "$*" >> "$ROOT/systemctl-calls"
    case "$*" in
        # a stopped user unit
        "--user is-active"*) return 3 ;;
        "is-active urnetwork.service") echo "${SYSTEM_STATE:-active}" ;;
        "is-active --quiet urnetwork.service") [ "${SYSTEM_STATE:-active}" = active ] ;;
        "show -p MainPID --value urnetwork.service")
            if [ -n "${SYSTEM_PID+x}" ]; then
                printf '%s\n' "$SYSTEM_PID"
            else
                echo . >> "$ROOT/pids"
                wc -l < "$ROOT/pids"
            fi ;;
        "show -p ActiveState -p MainPID urnetwork.service")
            # systemd 249 prints properties in unit order, not the asked order
            if [ -n "${SYSTEM_PID+x}" ]; then
                printf 'MainPID=%s\n' "$SYSTEM_PID"
            else
                echo . >> "$ROOT/pids"
                printf 'MainPID=%s\n' "$(wc -l < "$ROOT/pids")"
            fi
            printf 'ActiveState=%s\n' "${SYSTEM_STATE:-active}"
            ;;
    esac
}
sleep() { :; }
# tests are not root: record the owner instead of setting it
install() {
    if [ "$1 $3" = "-m -o" ]; then
        echo "$4 $6" >> "$ROOT/owners"
        command install -m "$2" "$5" "$6"
    else
        command install "$@"
    fi
}
pr_info() { :; }
pr_err() { fmt="$1"; shift; printf "ERROR: $fmt\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "WARN: $fmt\n" "$@"; }
ensure_extender_cap() { :; }
system_service=0
install_path="$ROOT/install"
system_unit_dir="$ROOT/etc/systemd/system"
system_service_file="$system_unit_dir/urnetwork.service"
system_request_verbs="restart start stop enable disable uninstall"
system_request_dir="$ROOT/var/lib/urnetwork-requests"
system_request_tag="urnet-tools-system-request-1"
system_systemctl_dirs="$ROOT/sysbin"
system_wait_limit=20
systemd_booted_dir="$ROOT/run/systemd/system"
system_unit_marker="# Installed by urnet-tools --system"
systemd_service="$ROOT/user/urnetwork.service"
has_systemd=1
mkdir -p "$install_path" "$system_unit_dir" "$systemd_booted_dir" "$ROOT/user" "$ROOT/var/lib"
''' + FUNCTIONS


def run(script, root):
    # root units run the systemctl found in system_systemctl_dirs, not one on PATH
    write_command(Path(root) / "sysbin", "systemctl", "exit 0")
    result = subprocess.run(
        [SHELL, "-c", PRELUDE + "\n" + script],
        env=dict(os.environ, ROOT=str(root)),
        text=True,
        capture_output=True,
    )
    return result


VERBS = ("restart", "start", "stop", "enable", "disable", "uninstall")


class SystemService(unittest.TestCase):
    def test_interrupted_restore_failure_does_not_claim_success(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = run(r'''
systemctl() { [ "$*" != "--user start urnetwork.service" ]; }
touch "$systemd_service"
user_unit_stopped=1
user_unit_was_active=1
system_took_over=0
install_interrupted
''', Path(tmp))
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("systemctl --user start urnetwork.service", result.stdout)
            self.assertIn("could not be restored", result.stdout)
            self.assertNotIn("stays as it was", result.stdout)

    def test_restore_reports_failed_user_commands(self):
        for command in ("enable urnetwork.service", "start urnetwork.service", "enable --now urnetwork-update.timer", "daemon-reload"):
            with self.subTest(command=command), tempfile.TemporaryDirectory() as tmp:
                script = r'''
systemctl() { [ "$*" != "--user $FAIL_COMMAND" ]; }
touch "$systemd_service"
user_unit_stopped=1
user_unit_was_active=1
if restore_user_service; then echo RESTORED; else echo FAILED; fi
'''
                result = run('FAIL_COMMAND="' + command + '"\n' + script, Path(tmp))
                self.assertIn("FAILED", result.stdout)
                self.assertIn("systemctl --user " + command, result.stdout)
                self.assertNotIn("RESTORED", result.stdout)

    def test_each_request_runs_one_fixed_command(self):
        want = {
            "restart": [
                "ExecStartPre=-/bin/systemctl reset-failed urnetwork.service",
                "ExecStart=/bin/systemctl --no-block try-restart urnetwork.service",
            ],
            "start": [
                "ExecStartPre=-/bin/systemctl reset-failed urnetwork.service",
                "ExecStart=/bin/systemctl --no-block start urnetwork.service",
            ],
            "stop": ["ExecStart=/bin/systemctl --no-block stop urnetwork.service"],
            "enable": ["ExecStart=/bin/systemctl enable urnetwork.service"],
            "disable": ["ExecStart=/bin/systemctl disable urnetwork.service"],
        }
        with tempfile.TemporaryDirectory() as tmp:
            for verb in VERBS:
                with self.subTest(verb=verb):
                    result = run(f"render_system_request_service {verb} /bin/systemctl", tmp)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    # a deleted or emptied request file runs nothing
                    self.assertIn(f"ConditionFileNotEmpty={tmp}/var/lib/urnetwork-requests/{verb}-request\n", result.stdout)
                    # repeated requests must not leave the path unit failed
                    self.assertIn("StartLimitIntervalSec=0\n", result.stdout)
                    commands = [line for line in result.stdout.splitlines() if line.startswith("Exec")]
                    # repeated writes run the command once a second at most
                    self.assertEqual(commands.pop(0), "ExecStartPre=/bin/sleep 1")
                    if verb in want:
                        self.assertEqual(commands, want[verb])
                        continue
                    etc = f"{tmp}/etc/systemd/system"
                    files = [f"{etc}/urnetwork.service"] + [
                        f"{etc}/urnetwork-{v}.{kind}" for v in VERBS for kind in ("path", "service")
                    ]
                    self.assertEqual(
                        commands,
                        [
                            "ExecStart=/bin/systemctl disable --now urnetwork.service",
                            "ExecStart=/bin/systemctl disable --now " + " ".join(f"urnetwork-{v}.path" for v in VERBS),
                            "ExecStart=/bin/rm -f " + " ".join(files),
                            f"ExecStart=/bin/rm -rf {tmp}/var/lib/urnetwork-requests",
                            "ExecStart=/bin/systemctl daemon-reload",
                        ],
                    )

    def test_service_unit_text(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = run('render_system_service alice', tmp)
            self.assertEqual(result.returncode, 0, result.stderr)
            want = f'''# Installed by urnet-tools --system. Remove with: urnet-tools uninstall
[Unit]
Description=URnetwork Provider
Wants=network-online.target
After=network-online.target

[Service]
# HotSwap needs notify and NotifyAccess=all to transfer MainPID.
# All supported providers send READY=1 at the startup barrier.
Type=notify
NotifyAccess=all
User=alice
Environment="HOST_HOSTNAME=testhost"
ExecStart={tmp}/install/bin/urnetwork provide
Restart=on-failure
RestartForceExitStatus=SIGPIPE
RestartSec=5
# the one privilege the extender needs: to listen on ports below 1024 (TCP 443)
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
'''
            self.assertEqual(result.stdout, want)

    def test_request_path_text(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = run('render_system_request_path restart', tmp)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout, f'''# Installed by urnet-tools --system
[Unit]
Description=Watch for a urnet-tools restart request for the URnetwork Provider

[Path]
PathChanged={tmp}/var/lib/urnetwork-requests/restart-request

[Install]
WantedBy=multi-user.target
''')

    def test_ownership_of_the_system_unit(self):
        with tempfile.TemporaryDirectory() as tmp:
            script = r'''
check() { if system_unit_ours; then echo "$1 ours"; else echo "$1 not ours"; fi; }
check absent
render_system_service alice > "$system_service_file"
check alice
render_system_service bob > "$system_service_file"
check bob
printf '[Unit]\nDescription=someone else\nUser=alice\n' > "$system_service_file"
check foreign
'''
            result = run(script, tmp)
            self.assertEqual(
                result.stdout.split("\n")[:4],
                ["absent not ours", "alice ours", "bob not ours", "foreign not ours"],
                result.stderr,
            )

    def test_want_system_service(self):
        with tempfile.TemporaryDirectory() as tmp:
            script = r'''
want_system_service && echo flag-off-yes || echo flag-off-no
system_service=1
want_system_service && echo flag-on-yes || echo flag-on-no
system_service=0
render_system_service alice > "$system_service_file"
want_system_service && echo installed-yes || echo installed-no
'''
            result = run(script, tmp)
            self.assertEqual(result.stdout.split(), ["flag-off-no", "flag-on-yes", "installed-yes"], result.stderr)

    def test_install_writes_the_units_and_takes_over_the_user_unit(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
printf '[Service]\n' > "$systemd_service"
user_unit_was_active=1
setup_system_service
echo "rc=$?"
[ -e "$systemd_service" ] && echo user-unit-left || echo user-unit-gone
'''
            result = run(script, root)
            self.assertIn("rc=0", result.stdout, result.stdout + result.stderr)
            self.assertIn("user-unit-gone", result.stdout)
            etc = root / "etc/systemd/system"
            requests = root / "var/lib/urnetwork-requests"
            service = (etc / "urnetwork.service").read_text()
            self.assertIn("User=alice\n", service)
            self.assertIn("AmbientCapabilities=CAP_NET_BIND_SERVICE\n", service)
            self.assertIn(f"PathChanged={requests}/restart-request", (etc / "urnetwork-restart.path").read_text())
            self.assertIn("try-restart urnetwork.service", (etc / "urnetwork-restart.service").read_text())
            # each request file is the user's, in a directory that is not, and
            # none keeps content that could run later
            owners = (root / "owners").read_text().split("\n")
            for verb in VERBS:
                self.assertIn(f"alice {requests}/{verb}-request", owners)
                self.assertEqual((requests / f"{verb}-request").read_text(), "")
            self.assertEqual(list((root / "install").iterdir()), [])
            # the user's update timer keeps running after logout
            self.assertIn("enable-linger alice", (root / "loginctl-calls").read_text())
            self.assertEqual((etc / "urnetwork.service").stat().st_mode & 0o777, 0o644)
            calls = (root / "systemctl-calls").read_text().splitlines()
            changes = [c for c in calls if not c.startswith(("is-active", "show", "--user is-active"))]
            self.assertEqual(
                changes,
                [
                    "daemon-reload",
                    "enable --now " + " ".join(f"urnetwork-{v}.path" for v in VERBS),
                    "enable urnetwork.service",
                    "--user disable --now urnetwork.service",
                    "--user daemon-reload",
                    "--user reset-failed urnetwork.service",
                ],
            )

    def test_the_move_names_the_drop_ins_it_does_not_take_over(self):
        for dropin in (True, False):
            with self.subTest(dropin=dropin), tempfile.TemporaryDirectory() as tmp:
                result = run(r'''
printf '[Service]\n' > "$systemd_service"
[ "$DROPIN" = False ] || {
    mkdir -p "$ROOT/user/urnetwork.service.d"
    printf '[Service]\nEnvironment="URNETWORK_STATE_DIR=/data/ur"\n' > "$ROOT/user/urnetwork.service.d/state.conf"
}
user_unit_was_active=1
setup_system_service
echo "rc=$?"
'''.replace("$DROPIN", str(dropin)), Path(tmp))
                output = result.stdout + result.stderr
                self.assertIn("rc=0", output)
                kept = Path(tmp) / "user/urnetwork.service.d/state.conf"
                self.assertEqual(kept.exists(), dropin)
                self.assertEqual(str(kept) in output, dropin, output)
                self.assertEqual("another login" in output, dropin, output)
                # the installer does not copy settings a user wrote into a root unit
                self.assertFalse((Path(tmp) / "etc/systemd/system/urnetwork.service.d").exists())

    def test_root_units_use_the_system_systemctl_not_the_users(self):
        # the harness redirects the lookup, so pin the installer's own value
        self.assertIn('\nsystem_systemctl_dirs="/usr/bin /bin"\n', SCRIPT)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "bin").mkdir()
            fake = root / "bin/systemctl"
            fake.write_text("#!/bin/sh\nexit 0\n")
            fake.chmod(0o755)
            result = run('unset -f systemctl; PATH="$ROOT/bin:$PATH"; setup_system_service; echo "rc=$?"', root)
            self.assertIn("rc=0", result.stdout, result.stdout + result.stderr)
            for unit in (root / "etc/systemd/system").glob("urnetwork*.service"):
                for line in unit.read_text().splitlines():
                    if line.startswith("Exec") and "systemctl" in line:
                        program = line.split("=", 1)[1].lstrip("-").split()[0]
                        self.assertEqual(program, str(root / "sysbin/systemctl"), unit.name)

    def test_a_failed_root_step_leaves_the_user_service_in_charge(self):
        steps = (
            "install -d*",
            "install*/urnetwork-restart.path",
            "install*/urnetwork.service",
            "systemctl daemon-reload",
            "systemctl enable --now*",
        )
        for step in steps:
            # one refused password prompt
            with self.subTest(step=step), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                script = r'''
printf '[Service]\n' > "$systemd_service"
user_unit_was_active=1
sudo() {
    if [ ! -e "$ROOT/failed" ]; then
        case "$*" in ''' + step.replace(" ", "\\ ").replace("\\ *", "*") + r''') : > "$ROOT/failed"; return 1 ;; esac
    fi
    "$@"
}
setup_system_service
echo "rc=$?"
'''
                result = run(script, root)
                self.assertTrue((root / "failed").exists(), "the step never ran")
                self.assertIn("rc=1", result.stdout, result.stdout + result.stderr)
                self.assertTrue((root / "user/urnetwork.service").exists())
                self.assertEqual(sorted(p.name for p in (root / "etc/systemd/system").iterdir()), [])
                self.assertNotIn("--user disable", (root / "systemctl-calls").read_text() if (root / "systemctl-calls").exists() else "")

    def test_a_service_that_never_becomes_active_is_a_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
printf '[Service]\n' > "$systemd_service"
user_unit_was_active=1
SYSTEM_STATE=activating
setup_system_service
echo "rc=$?"
'''
            result = run(script, root)
            self.assertIn("rc=1", result.stdout, result.stdout + result.stderr)
            self.assertTrue((root / "user/urnetwork.service").exists())
            self.assertEqual(list((root / "etc/systemd/system").iterdir()), [])
            self.assertEqual((root / "var/lib/urnetwork-requests/start-request").exists(), False)

    def test_a_unit_that_is_not_ours_is_left_alone(self):
        foreign = {
            "hand written": "[Service]\nUser=nobody\n",
            "another user's": "# Installed by urnet-tools --system. x\n[Service]\nUser=bob\n",
        }
        for name, text in foreign.items():
            for file in ("urnetwork.service", "urnetwork-stop.service"):
                if name == "another user's" and file != "urnetwork.service":
                    continue
                with self.subTest(name=name, file=file), tempfile.TemporaryDirectory() as tmp:
                    root = Path(tmp)
                    unit = root / "etc/systemd/system" / file
                    unit.parent.mkdir(parents=True)
                    unit.write_text(text)
                    result = run('setup_system_service; echo "rc=$?"', root)
                    self.assertIn("rc=1", result.stdout, result.stdout + result.stderr)
                    self.assertEqual(unit.read_text(), text)
                    self.assertEqual([p.name for p in unit.parent.iterdir()], [file])

    def test_setup_empties_old_requests(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
setup_system_service
for verb in $system_request_verbs; do echo old > "$system_request_dir/$verb-request"; done
setup_system_service
echo "rc=$?"
'''
            result = run(script, root)
            self.assertIn("rc=0", result.stdout, result.stdout + result.stderr)
            for verb in VERBS:
                self.assertEqual((root / f"var/lib/urnetwork-requests/{verb}-request").read_text(), "", verb)

    def test_an_active_service_with_pid_zero_or_empty_is_not_success(self):
        for pid in ("0", ""):
            with self.subTest(pid=pid), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                script = r'''
SYSTEM_STATE=active
SYSTEM_PID=''' + pid + r'''
system_wait active ""
echo "rc=$?"
'''
                result = run(script, root)
                self.assertIn("rc=1", result.stdout, result.stdout + result.stderr)
                calls = (root / "systemctl-calls").read_text().splitlines()
                self.assertNotIn("is-active urnetwork.service", calls)
                self.assertIn("show -p ActiveState -p MainPID urnetwork.service", calls)
                self.assertNotIn("show -p MainPID --value urnetwork.service", calls)

    def test_a_restart_waits_for_a_changed_nonzero_pid(self):
        for pid, old, want in (("4321", "1234", "0"), ("1234", "1234", "1"), ("0", "1234", "1")):
            with self.subTest(pid=pid, old=old), tempfile.TemporaryDirectory() as tmp:
                script = r'''
SYSTEM_STATE=active
SYSTEM_PID=''' + pid + r'''
system_wait active ''' + old + r'''
echo "rc=$?"
'''
                result = run(script, Path(tmp))
                self.assertIn("rc=" + want, result.stdout, result.stdout + result.stderr)

    def test_the_script_empties_its_request_after_the_result(self):
        for verb, state in (("start", "active"), ("stop", "inactive"), ("restart", "active")):
            with self.subTest(verb=verb), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                script = r'''
setup_system_service
SYSTEM_STATE=''' + state + r'''
# what the request held while the script waited
system_wait() { cat "$system_request_dir/''' + verb + r'''-request" > "$ROOT/sent"; }
system_service_request ''' + verb + r'''
echo "rc=$?"
'''
                result = run(script, root)
                self.assertIn("rc=0", result.stdout, result.stdout + result.stderr)
                self.assertTrue((root / "sent").read_text().startswith("urnet-tools-system-request-1 "))
                self.assertEqual((root / f"var/lib/urnetwork-requests/{verb}-request").read_text(), "")

    def test_rollback_stops_the_system_service_as_well_as_disabling_it(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
system_installed=1
system_requested=0
system_took_over=0
system_tmp="$ROOT/tmp"
mkdir -p "$system_tmp/old"
render_system_service alice > "$system_service_file"
system_files="urnetwork.service"
system_rollback
'''
            result = run(script, root)
            self.assertEqual(result.returncode, 0, result.stderr)
            calls = (root / "systemctl-calls").read_text().splitlines()
            self.assertIn("disable --now urnetwork.service", calls)
            self.assertNotIn("disable urnetwork.service", calls)
            self.assertFalse((root / "etc/systemd/system/urnetwork.service").exists())

    def test_an_interrupt_rolls_back_and_restores_the_running_user_service(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
user_unit_stopped=1
user_unit_was_active=1
system_installed=1
system_requested=0
system_took_over=0
system_tmp="$ROOT/tmp"
mkdir -p "$system_tmp/old"
printf '[Service]\n' > "$systemd_service"
render_system_service alice > "$system_service_file"
system_files="urnetwork.service"
install_interrupted
echo after
'''
            result = run(script, root)
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertNotIn("after", result.stdout)
            self.assertIn("Install interrupted", result.stdout)
            calls = (root / "systemctl-calls").read_text().splitlines()
            self.assertIn("disable --now urnetwork.service", calls)
            self.assertIn("--user daemon-reload", calls)
            self.assertIn("--user enable urnetwork.service", calls)
            self.assertIn("--user start urnetwork.service", calls)
            self.assertIn("--user enable --now urnetwork-update.timer", calls)
            self.assertFalse((root / "etc/systemd/system/urnetwork.service").exists())
            self.assertTrue((root / "user/urnetwork.service").exists())
            self.assertFalse((root / "tmp").exists(), "the interrupt left system_tmp")

    def test_an_interrupt_keeps_a_system_service_that_already_took_over(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
user_unit_stopped=1
user_unit_was_active=1
system_installed=1
system_requested=0
system_took_over=1
system_tmp="$ROOT/tmp"
mkdir -p "$system_tmp/old"
render_system_service alice > "$system_service_file"
system_files="urnetwork.service"
install_interrupted
'''
            result = run(script, root)
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            calls = (root / "systemctl-calls").read_text().splitlines() if (root / "systemctl-calls").exists() else []
            self.assertFalse([c for c in calls if not c.startswith(("is-active", "show"))], calls)
            self.assertTrue((root / "etc/systemd/system/urnetwork.service").exists())
            self.assertIn("The system service stays in place.", result.stdout)
            self.assertNotIn("stays as it was", result.stdout)
            self.assertFalse((root / "tmp").exists(), "the interrupt left system_tmp")

    def _interrupt_a_restart_on_a_new_binary(self, root, extra=""):
        """An active system service, a swapped binary, and a Ctrl-C while the
        installer waits for the service to come up on it."""
        result = run(r'''
mkdir -p "$install_path/bin"
echo OLD > "$install_path/bin/urnetwork.old"
echo NEW > "$install_path/bin/urnetwork"
provider_swap_pending=1
system_took_over=0
system_tmp="$ROOT/tmp"
mkdir -p "$system_tmp/old"
render_system_service alice > "$system_service_file"
cp "$system_service_file" "$system_tmp/old/urnetwork.service"
system_files="urnetwork.service"
system_was_active=1
system_installed=0
system_requested=1
''' + extra + "\ninstall_interrupted\n", root)
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        calls = root / "systemctl-calls"
        return result, (root / "install/bin/urnetwork").read_text().strip(), calls.read_text().splitlines() if calls.exists() else []

    def test_an_interrupt_puts_the_previous_binary_back(self):
        for installed in ("0", "1"):
            with self.subTest(system_installed=installed), tempfile.TemporaryDirectory() as tmp:
                result, binary, calls = self._interrupt_a_restart_on_a_new_binary(Path(tmp), "system_installed=" + installed)
                self.assertEqual(binary, "OLD")
                self.assertIn("restart urnetwork.service", calls)
                self.assertIn("The provider stays as it was.", result.stdout)

    def test_an_interrupt_keeps_the_new_binary_of_a_service_that_took_over(self):
        with tempfile.TemporaryDirectory() as tmp:
            _, binary, calls = self._interrupt_a_restart_on_a_new_binary(Path(tmp), "system_took_over=1")
            self.assertEqual(binary, "NEW")
            self.assertNotIn("restart urnetwork.service", calls)

    def test_an_interrupt_ignores_a_backup_from_an_earlier_install(self):
        with tempfile.TemporaryDirectory() as tmp:
            _, binary, _ = self._interrupt_a_restart_on_a_new_binary(Path(tmp), "provider_swap_pending=0")
            self.assertEqual(binary, "NEW")

    def test_an_interrupt_that_cannot_restore_does_not_claim_success(self):
        for name, extra in {
            "binary": "mv() { return 1; }",
            "restart": 'sudo() { [ "$2" != restart ] && "$@"; }',
        }.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                result, _, _ = self._interrupt_a_restart_on_a_new_binary(Path(tmp), extra)
                self.assertIn("Install interrupted", result.stdout)
                self.assertNotIn("The provider stays as it was.", result.stdout)

    def test_a_failed_setup_rolls_back_once_and_keeps_the_restored_unit(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
render_system_service alice > "$system_service_file"
user_unit_stopped=1
user_unit_was_active=1
system_install() {
    system_installed=1
    system_files="urnetwork.service"
    mkdir -p "$system_tmp/old"
    cp "$system_service_file" "$system_tmp/old/urnetwork.service"
    printf '# new unit\n' > "$system_service_file"
    return 1
}
setup_system_service
echo "setup=$? installed=$system_installed"
# the rest of the install runs, then a Ctrl-C arrives
install_interrupted
'''
            result = run(script, root)
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertIn("setup=1 installed=0", result.stdout)
            service = root / "etc/systemd/system/urnetwork.service"
            self.assertTrue(service.exists(), result.stdout + result.stderr)
            self.assertIn("User=alice", service.read_text())
            self.assertNotIn("# new unit", service.read_text())
            calls = (root / "systemctl-calls").read_text().splitlines() if (root / "systemctl-calls").exists() else []
            self.assertNotIn("disable --now urnetwork.service", calls)
            self.assertFalse((root / "tmp").exists())

    def _dropped_session_state(self, extra=""):
        return r'''
mkdir -p "$system_request_dir"
system_tmp="$ROOT/tmp"
mkdir -p "$system_tmp/new" "$system_tmp/old"
system_files=""
for verb in $system_request_verbs; do
    render_system_request_path "$verb" > "$system_unit_dir/urnetwork-$verb.path"
    render_system_request_service "$verb" /bin/systemctl > "$system_unit_dir/urnetwork-$verb.service"
    : > "$system_request_dir/$verb-request"
    system_files="$system_files urnetwork-$verb.path urnetwork-$verb.service"
done
system_files="$system_files urnetwork.service"
render_system_service alice > "$system_service_file"
system_installed=1
system_requested=0
system_took_over=0
user_unit_stopped=1
user_unit_was_active=1
printf '[Service]\n' > "$systemd_service"
# the terminal dropped: no sudo step can ask for or reuse the password
sudo() { printf '%s\n' "$*" >> "$ROOT/sudo-calls"; return 1; }
''' + extra + r'''
install_interrupted
echo after
'''

    def test_a_dropped_session_rolls_back_through_the_uninstall_request(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = self._dropped_session_state(r'''
# the installed uninstall path unit runs these as root
sleep() {
    [ -s "$system_request_dir/uninstall-request" ] || return 0
    cp "$system_request_dir/uninstall-request" "$ROOT/uninstall-request"
    rm -f "$system_service_file" "$system_unit_dir"/urnetwork-*.path "$system_unit_dir"/urnetwork-*.service
    rm -rf "$system_request_dir"
}
''')
            result = run(script, root)
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertIn("Install interrupted", result.stdout)
            self.assertNotIn("after", result.stdout)
            self.assertTrue((root / "uninstall-request").exists(), result.stdout + result.stderr)
            self.assertTrue((root / "uninstall-request").read_text().startswith("urnet-tools-system-request-1 "))
            self.assertEqual(sorted(p.name for p in (root / "etc/systemd/system").iterdir()), [])
            sudo_calls = (root / "sudo-calls").read_text().splitlines()
            etc = str(root / "etc/systemd/system")
            self.assertIn("systemctl disable --now urnetwork.service", sudo_calls)
            self.assertIn("systemctl daemon-reload", sudo_calls)
            self.assertIn(f"rm -rf {root}/var/lib/urnetwork-requests", sudo_calls)
            self.assertIn(f"rm -f {etc}/urnetwork.service", sudo_calls)
            for verb in VERBS:
                self.assertIn(f"systemctl disable --now urnetwork-{verb}.path", sudo_calls)
                self.assertIn(f"rm -f {etc}/urnetwork-{verb}.path", sudo_calls)
                self.assertIn(f"rm -f {etc}/urnetwork-{verb}.service", sudo_calls)
            calls = (root / "systemctl-calls").read_text().splitlines()
            for call in ("--user daemon-reload", "--user enable urnetwork.service", "--user start urnetwork.service"):
                self.assertIn(call, calls)

    def test_a_dropped_session_keeps_the_user_service_off_when_the_system_unit_stays(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = self._dropped_session_state(r'''
systemctl() {
    printf '%s\n' "$*" >> "$ROOT/systemctl-calls"
    case "$*" in
        "is-active --quiet urnetwork-uninstall.path") return 1 ;;
        "is-enabled urnetwork.service") echo enabled ;;
        "--user is-active"*) return 3 ;;
    esac
    return 0
}
''')
            result = run(script, root)
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertTrue((root / "etc/systemd/system/urnetwork.service").exists())
            self.assertFalse((root / "uninstall-request").exists())
            calls = (root / "systemctl-calls").read_text().splitlines()
            self.assertNotIn("--user enable urnetwork.service", calls)
            self.assertNotIn("--user start urnetwork.service", calls)
            self.assertIn("Could not remove the new system service", result.stdout)

    def test_a_rollback_of_an_existing_service_does_not_use_the_uninstall_request(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
system_tmp="$ROOT/tmp"
mkdir -p "$system_request_dir" "$system_tmp/old"
render_system_service alice > "$system_service_file"
cp "$system_service_file" "$system_tmp/old/urnetwork.service"
printf '# new unit\n' > "$system_service_file"
: > "$system_request_dir/uninstall-request"
system_files="urnetwork.service"
system_installed=1
system_requested=0
sudo() { return 1; }
system_rollback
'''
            result = run(script, root)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual((root / "var/lib/urnetwork-requests/uninstall-request").read_text(), "")
            self.assertFalse((root / "var/lib/urnetwork-requests").joinpath("used").exists())

    def test_a_request_prints_a_line_before_waiting(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
setup_system_service
pr_info() { fmt="$1"; shift; printf "INFO: $fmt\\n" "$@"; }
rm -f "$ROOT/systemctl-calls"
system_service_request start
echo "rc=$?"
'''
            result = run(script, root)
            self.assertIn("rc=0", result.stdout, result.stdout + result.stderr)
            self.assertIn("Waiting for urnetwork.service to start", result.stdout)

    def test_an_older_urnet_tools_keeps_the_user_service(self):
        for content, want in (("old binary", "0"), ("x urnet-tools-system-request-1 y", "1")):
            with self.subTest(content=content), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "install/bin").mkdir(parents=True)
                (root / "install/bin/urnet-tools").write_text(content)
                result = run('system_service=1; drop_system_service_for_old_tool; echo "system_service=$system_service"', root)
                self.assertIn(f"system_service={want}", result.stdout, result.stdout + result.stderr)
                self.assertEqual("older" in result.stdout, want == "0", result.stdout)

    def test_the_tool_is_checked_before_the_offer(self):
        body = SCRIPT[SCRIPT.index("\ndo_install ()\n"):]
        tool = body.index("install_downloaded_tool")
        check = body.find("\n    drop_system_service_for_old_tool\n")
        offer = body.index("offer_extender_capability \"$install_path")
        self.assertTrue(tool < check < offer < body.index("setup_system_service; then"), (tool, check, offer))

    def test_a_failed_setup_restores_the_user_service_and_continues(self):
        start = SCRIPT.index('    if [ "$system_service" -eq 1 ]; then\n        if ! setup_system_service')
        end = SCRIPT.index("        install_openrc_units || exit 1", start)
        block = SCRIPT[start:SCRIPT.rindex("\n    if ", start, end)]
        for offered in ("0", "1"):
            with self.subTest(offered=offered), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                script = r'''
printf '[Service]\n' > "$systemd_service"
system_service=1
extender_offer_system=''' + offered + r'''
user_unit_was_active=1
user_unit_stopped=1
operation=install
install_failed=0
setup_system_service() { return 1; }
''' + block + r'''
echo "rc=$? install_failed=$install_failed continued=yes"
'''
                result = run(script, root)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("rc=0 install_failed=1 continued=yes", result.stdout)
                calls = (root / "systemctl-calls").read_text().splitlines()
                for call in ("--user daemon-reload", "--user enable urnetwork.service", "--user start urnetwork.service"):
                    self.assertIn(call, calls)

    def test_a_failed_setup_that_cannot_restore_the_binary_does_not_claim_success(self):
        start = SCRIPT.index('    if [ "$system_service" -eq 1 ]; then\n        if ! setup_system_service')
        end = SCRIPT.index("        install_openrc_units || exit 1", start)
        block = SCRIPT[start:SCRIPT.rindex("\n    if ", start, end)]
        for name, extra in {
            "binary": "mv() { return 1; }",
            "restart": 'sudo() { [ "$2" != restart ] && "$@"; }',
        }.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                script = r'''
mkdir -p "$install_path/bin"
echo NEW > "$install_path/bin/urnetwork"
echo OLD > "$install_path/bin/urnetwork.old"
printf '[Service]\n' > "$systemd_service"
system_service=1
system_was_active=1
provider_swap_pending=1
user_unit_stopped=0
operation=install
install_failed=0
setup_system_service() { return 1; }
''' + extra + "\n" + block + r'''
echo "install_failed=$install_failed continued=yes"
'''
                result = run(script, root)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("install_failed=1 continued=yes", result.stdout)
                self.assertIn("could not be fully restored", result.stdout)
                self.assertNotIn("The provider stays as it was.", result.stdout)

    def test_a_failed_system_setup_still_finishes_the_install_then_fails(self):
        body = SCRIPT[SCRIPT.index("\ndo_install ()\n"):]
        failure = body.index("install_failed=1")
        after = body[failure:]
        for step in ('.version', "ensure_tools_on_path", "add_path_blocks", "installer_linger_summary"):
            self.assertIn(step, after)
        final = after.index('if [ "${install_failed:-0}" -eq 1 ]; then')
        self.assertGreater(final, after.index("installer_linger_summary"))
        self.assertIn("exit 1", after[final:final + 200])

    def test_uninstall_keeps_the_files_of_a_user_service_that_does_not_stop(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # HOME moves first: do_uninstall removes directories under it
            script = r'''
HOME="$ROOT/home"
export HOME
[ "$HOME" = "$ROOT/home" ] || exit 9
mkdir -p "$HOME/.config/systemd/user" "$HOME/.urnetwork" "$install_path/bin"
printf '[Service]\n' > "$HOME/.config/systemd/user/urnetwork.service"
echo login > "$HOME/.urnetwork/jwt"
echo binary > "$install_path/bin/urnetwork"
has_openrc=0
openrc_maybe_redirect_install_path() { :; }
system_unit_ours() { return 1; }
remove_tool_links() { :; }
remove_path_block() { :; }
systemctl() { case "$*" in "--user disable --now urnetwork.service") return 1 ;; esac; }
''' + function("do_uninstall") + "\ndo_uninstall -B\n"
            result = run(script, root)
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertTrue((root / "install/bin/urnetwork").exists(), result.stdout)
            self.assertTrue((root / "home/.urnetwork/jwt").exists(), result.stdout)
            self.assertTrue((root / "home/.config/systemd/user/urnetwork.service").exists(), result.stdout)
            self.assertIn("were kept", result.stdout)

    def test_a_second_install_changes_nothing_and_restarts_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
setup_system_service
rm -f "$ROOT/systemctl-calls"
setup_system_service
echo "rc=$?"
'''
            result = run(script, root)
            self.assertIn("rc=0", result.stdout, result.stdout + result.stderr)
            calls = (root / "systemctl-calls").read_text().splitlines()
            # nothing changed and the units are on: no call needs root
            self.assertEqual([c for c in calls if not c.startswith(("is-active", "show", "--user"))], [])

    def test_a_changed_unit_restarts_a_running_provider(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
setup_system_service
printf '%s\n' '# Installed by urnet-tools --system. Remove with: urnet-tools uninstall' 'User=alice' 'Restart=no' > "$system_service_file"
system_wait() { cat "$system_request_dir/restart-request" > "$ROOT/sent"; }
setup_system_service
'''
            result = run(script, root)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertTrue((root / "sent").read_text().strip())
            self.assertIn("Restart=on-failure", (root / "etc/systemd/system/urnetwork.service").read_text())

    def test_install_refuses_without_systemd_as_init(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = run('rmdir "$systemd_booted_dir"; setup_system_service; echo "rc=$?"', tmp)
            self.assertIn("rc=1", result.stdout)
            self.assertIn("needs systemd as the init system", result.stdout)
            self.assertFalse((Path(tmp) / "etc/systemd/system/urnetwork.service").exists())
            self.assertFalse((Path(tmp) / "systemctl-calls").exists())

    def test_a_user_asks_for_a_restart_through_the_request_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
setup_system_service
rm -f "$ROOT/systemctl-calls"
system_wait() { cat "$system_request_dir/restart-request" > "$ROOT/sent"; }
system_service_restart
echo "rc=$?"
'''
            result = run(script, root)
            self.assertIn("rc=0", result.stdout, result.stderr)
            self.assertTrue((root / "sent").read_text().strip())
            calls = (root / "systemctl-calls").read_text().splitlines()
            self.assertEqual([c for c in calls if not c.startswith(("is-active", "show"))], [])

    def test_root_restarts_a_running_provider_directly(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            result = run('id() { case "$1" in -u) echo 0 ;; -un) echo root ;; esac; }; system_service_restart', root)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual((root / "systemctl-calls").read_text().splitlines(), ["try-restart urnetwork.service"])

    def test_the_installer_documents_the_option(self):
        self.assertIn("--system                Install or reinstall: run the provider as a system service", SCRIPT)
        # the global options, then the install and reinstall options
        self.assertEqual(SCRIPT.count("--system)\n"), 3)
        self.assertIn("--system needs systemd as the init system", SCRIPT)

    def test_the_user_unit_is_written_until_the_system_service_replaces_it(self):
        # flag 0: the offer is accepted after prepare. 1: --system from the start
        for existing, flag in (("absent", "0"), ("present", "0"), ("absent", "1"), ("present", "1")):
            with self.subTest(existing=existing, flag=flag), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "user").mkdir()
                (root / "install").mkdir()
                service = root / "user/urnetwork.service"
                if existing == "present":
                    service.write_text("[Service]\nType=simple\n")
                script = r'''
system_service=''' + flag + r'''
systemd_units_stopped=0
systemd_userdir="$ROOT/user"
sanitize_restart_dropins() { :; }
''' + function("install_systemd_units") + r'''
install_systemd_units prepare
[ -e "$systemd_service" ] && echo "prepared=$systemd_service"
echo "candidates=$(find "$systemd_userdir" -name 'urnetwork.service.new.*' | wc -l)"
echo "backups=$(find "$systemd_userdir" -name 'urnetwork.service.old' | wc -l)"
system_service=1
install_systemd_units
echo "rc=$?"
echo "candidates-after=$(find "$systemd_userdir" -name 'urnetwork.service.new.*' | wc -l)"
echo "backups-after=$(find "$systemd_userdir" -name 'urnetwork.service.old' | wc -l)"
echo "linger=$installer_linger_user"
'''
                result = run(script, root)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("rc=0", result.stdout)
                self.assertIn("candidates-after=0", result.stdout)
                self.assertIn("backups-after=0", result.stdout)
                self.assertIn("linger=alice", result.stdout)
                self.assertIn("ExecStart=" + str(root / "install/bin/urnetwork") + " provide", service.read_text())
                calls = (root / "systemctl-calls").read_text().splitlines()
                self.assertNotIn("--user enable urnetwork.service", calls)
                self.assertNotIn("--user start urnetwork.service", calls)
                self.assertIn("--user enable --now urnetwork-update.timer", calls)


if __name__ == "__main__":
    unittest.main()
