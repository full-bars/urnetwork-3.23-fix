#!/usr/bin/env python3
"""Check the installer's --system service: the unit text and the install steps.

Nothing here touches a real systemd. systemctl, sudo, id and hostname are shell
functions, the unit directory is a temp directory, and the install path is a
temp path.
"""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

INSTALLER = Path(__file__).resolve().parent / "Provider_Install_Linux.sh"
SCRIPT = INSTALLER.read_text()


def function(name):
    start = SCRIPT.index(name + " ()\n{\n")
    return SCRIPT[start:SCRIPT.index("\n}\n", start) + 3]


FUNCTIONS = "\n".join(
    function(n)
    for n in (
        "system_request_file",
        "system_unit_ours",
        "want_system_service",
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
    # a stopped user unit; the system unit answers as running
    case "$*" in "--user is-active"*) return 3 ;; esac
    return 0
}
pr_info() { :; }
pr_err() { fmt="$1"; shift; printf "ERROR: $fmt\n" "$@"; }
system_service=0
install_path="$ROOT/install"
system_unit_dir="$ROOT/etc/systemd/system"
system_service_file="$system_unit_dir/urnetwork.service"
system_request_verbs="restart start stop enable disable uninstall"
systemd_booted_dir="$ROOT/run/systemd/system"
system_unit_marker="# Installed by urnet-tools --system"
systemd_service="$ROOT/user/urnetwork.service"
has_systemd=1
mkdir -p "$install_path" "$system_unit_dir" "$systemd_booted_dir" "$ROOT/user"
''' + FUNCTIONS


def run(script, root):
    result = subprocess.run(
        ["sh", "-c", PRELUDE + "\n" + script],
        env=dict(os.environ, ROOT=str(root)),
        text=True,
        capture_output=True,
    )
    return result


VERBS = ("restart", "start", "stop", "enable", "disable", "uninstall")


class SystemService(unittest.TestCase):
    def test_each_request_runs_one_fixed_command(self):
        want = {
            "restart": ["ExecStart=/bin/systemctl --no-block try-restart urnetwork.service"],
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
                    self.assertIn(f"ConditionFileNotEmpty={tmp}/install/.{verb}-request\n", result.stdout)
                    # repeated requests must not leave the path unit failed
                    self.assertIn("StartLimitIntervalSec=0\n", result.stdout)
                    commands = [line for line in result.stdout.splitlines() if line.startswith("Exec")]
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
PathChanged={tmp}/install/.restart-request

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
[ -s "$install_path/.restart-request" ] && echo request-file || echo no-request-file
'''
            result = run(script, root)
            self.assertIn("rc=0", result.stdout, result.stdout + result.stderr)
            self.assertIn("user-unit-gone", result.stdout)
            self.assertIn("request-file", result.stdout)
            etc = root / "etc/systemd/system"
            service = (etc / "urnetwork.service").read_text()
            self.assertIn("User=alice\n", service)
            self.assertIn("AmbientCapabilities=CAP_NET_BIND_SERVICE\n", service)
            self.assertIn("PathChanged=" + str(root / "install/.restart-request"), (etc / "urnetwork-restart.path").read_text())
            self.assertIn("try-restart urnetwork.service", (etc / "urnetwork-restart.service").read_text())
            # the running provider moved over through the start request, and no
            # other request has content, so none of them runs
            self.assertTrue((root / "install/.start-request").read_text().strip().isdigit())
            for verb in ("stop", "enable", "disable", "uninstall"):
                self.assertEqual((root / f"install/.{verb}-request").read_text(), "")
            # the user's update timer keeps running after logout
            self.assertIn("enable-linger alice", (root / "loginctl-calls").read_text())
            self.assertEqual((etc / "urnetwork.service").stat().st_mode & 0o777, 0o644)
            calls = (root / "systemctl-calls").read_text().splitlines()
            self.assertEqual(
                calls,
                [
                    "--user disable --now urnetwork.service",
                    "--user is-active --quiet urnetwork.service",
                    "--user daemon-reload",
                    "--user reset-failed urnetwork.service",
                    "daemon-reload",
                    "enable --now " + " ".join(f"urnetwork-{v}.path" for v in VERBS),
                    "enable urnetwork.service",
                ],
            )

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
            self.assertEqual([c for c in calls if not c.startswith(("is-active", "--user"))], [])

    def test_a_changed_unit_restarts_a_running_provider(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = r'''
setup_system_service
printf '%s\n' '# Installed by urnet-tools --system. Remove with: urnet-tools uninstall' 'User=alice' 'Restart=no' > "$system_service_file"
rm -f "$ROOT/systemctl-calls"
setup_system_service
'''
            result = run(script, root)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            calls = (root / "systemctl-calls").read_text().splitlines()
            self.assertIn("try-restart urnetwork.service", calls)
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
            result = run('system_service_restart; echo "rc=$?"', root)
            self.assertIn("rc=0", result.stdout, result.stderr)
            self.assertTrue((root / "install/.restart-request").read_text().strip().isdigit())
            self.assertFalse((root / "systemctl-calls").exists())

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

    def test_accepting_the_port_443_offer_cleans_up_the_prepared_user_unit(self):
        for existing in ("absent", "present"):
            with self.subTest(existing=existing), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "user").mkdir()
                (root / "install").mkdir()
                service = root / "user/urnetwork.service"
                if existing == "present":
                    service.write_text("[Service]\nType=simple\n")
                script = r'''
system_service=0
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
                self.assertIn("candidates=1", result.stdout)
                expected_backups = 1 if existing == "present" else 0
                self.assertIn(f"backups={expected_backups}", result.stdout)
                self.assertIn("rc=0", result.stdout)
                self.assertIn("candidates-after=0", result.stdout)
                self.assertIn("backups-after=0", result.stdout)
                self.assertIn("linger=alice", result.stdout)
                calls = (root / "systemctl-calls").read_text().splitlines()
                self.assertNotIn("--user enable urnetwork.service", calls)
                self.assertIn("--user enable --now urnetwork-update.timer", calls)


if __name__ == "__main__":
    unittest.main()
