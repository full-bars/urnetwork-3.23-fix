#!/usr/bin/env python3
"""Check what a refused, failed or interrupted Linux install leaves behind.

Nothing here touches a real service. rc-service and rc-update are stub commands,
systemctl and id are shell functions, and every path is inside a temp directory.
"""
import os
from pathlib import Path
import shutil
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
    start = SCRIPT.find("\n" + name + " ()\n{\n")
    if start < 0:
        return ""
    # the end of a function is a brace alone on a line, followed by a blank line
    # and by a comment, a function or an assignment: the init script inside
    # install_openrc_units has braces of its own
    at = start
    while True:
        at = SCRIPT.index("\n}\n", at + 1)
        body = SCRIPT[start + 1:at + 3]
        if subprocess.run([SHELL, "-n", "-c", body], capture_output=True).returncode == 0:
            return body


# the service: running while $ROOT/running exists. It starts the command that
# the init script names, and records which binary that was.
RC_SERVICE = r'''
echo "$2" >> "$ROOT/rc-calls"
case "$2" in
    status) [ -f "$ROOT/running" ] ;;
    stop) rm -f "$ROOT/running" ;;
    start | restart)
        service_command="$(sed -n 's/^command="\(.*\)"$/\1/p' "$ROOT/init.d")"
        [ -f "$service_command" ] || exit 1
        cat "$service_command" > "$ROOT/running" ;;
esac
'''
RC_UPDATE = '[ "${FAIL:-}" != rc-update ]'
# a service that refuses to start and accepts every other action
RC_SERVICE_CANNOT_START = 'case "$2" in start) exit 1 ;; esac'

PRELUDE = r'''
pr_info() { fmt="$1"; shift; printf "INFO: $fmt\n" "$@"; }
pr_warn() { fmt="$1"; shift; printf "WARN: $fmt\n" "$@"; }
pr_err() { fmt="$1"; shift; printf "ERROR: $fmt\n" "$@"; }
id() { case "$1" in -u) echo 0 ;; -un) echo root ;; esac; }
PATH="$ROOT/bin:$PATH"
systemctl() { echo "$*" >> "$ROOT/systemctl-calls"; }
ensure_extender_cap() { :; }
report_extender_port() { :; }
offer_extender_capability() { :; }
drop_system_service_for_old_tool() { :; }
system_unit_ours() { return 1; }
install_logo() { :; }
install_downloader() { :; }
install_json_parser() { :; }
func_root_guard() { :; }
get_version_from_api_response() { printf vtest; }
get_release_date_from_api_response() { printf 2; }
network_fetch() { printf '{}'; }
release_lists_asset() { return 0; }
get_asset_digest_from_api_response() { :; }
installer_linger_final_check() { :; }
openrc_pause_update_entry() { :; }
openrc_restore_update_entry() { :; }
openrc_finalize_root_paths() { [ "${FAIL:-}" != finalize ]; }
openrc_prompt_auth() { :; }
ensure_tools_on_path() { [ "${FAIL:-}" != late-interrupt ] || kill -TERM "$$"; }
add_path_blocks() { :; }
sleep() { :; }
download_asset() { printf payload > "$2"; }
prepare_release() {
    tmpdir="$(mktemp -d "$ROOT/work.XXXXXX")"
    mkdir -p "$tmpdir/linux/amd64"
    printf 'new binary' > "$tmpdir/linux/amd64/provider"
    printf 'tool' > "$tmpdir/urnet-tools"
}
cp() {
    case "$*" in
        *"/linux/amd64/provider "*)
            case "${FAIL:-}" in
                stage) echo 'No space left on device' >&2; return 1 ;;
                interrupt) kill -TERM "$$" ;;
            esac ;;
    esac
    command cp "$@"
}
mv() {
    command mv "$@" || return 1
    # after the new binary replaced the old one
    case "${FAIL:-}:$*" in swapped-interrupt:*"/bin/urnetwork") FAIL=; kill -TERM "$$" ;; esac
}

FORCE=1
tag=vtest
operation=install
arch=amd64
api_base=mock
urnet_dl_base=mock
urnet_github_dl_base=mock
urnet_install_url=mock
URNETWORK_NO_DOWNLOAD_TARBALL=''
script_rundir="$ROOT"
system_service=0
systemd_units_stopped=0
openrc_units_stopped=0
openrc_swap_pending=0
install_path_explicit=0
has_systemd=0
has_openrc=1
openrc_user=root
openrc_initd_file="$ROOT/init.d"
openrc_install_root="$ROOT/lib/urnetwork-provider"
openrc_user_home() { printf '%s' "$ROOT/home"; }
systemd_service="$ROOT/units/urnetwork.service"
system_service_file="$ROOT/etc/urnetwork.service"
install_path="$ROOT/roothome/provider"
version_file="$install_path/.version"
mkdir -p "$ROOT/home" "$ROOT/units"
''' + "\n".join(function(n) for n in (
    "openrc_service_running",
    "openrc_maybe_redirect_install_path",
    "openrc_path_has_no_symlink",
    "openrc_remove_legacy_tree",
    "openrc_state_symlink_refused",
    "openrc_rollback_binary_swap",
    "openrc_resolve_parent",
    "stop_openrc_units",
    "install_openrc_units",
    "urnetwork_service_restart_hint",
    "restore_system_binary",
    "restore_openrc_binary",
    "restore_user_service",
    "start_stopped_openrc",
    "restore_swapped_binary",
    "restart_stopped_provider",
    "install_interrupted",
    "do_install",
)) + "\n"


def init_script(binary):
    return 'command="%s"\n' % binary


class FailedUpdate(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.home = self.root / "home"
        self.home.mkdir()
        self.legacy = self.home / ".local/share/urnetwork-provider"
        self.tree = self.root / "lib/urnetwork-provider"
        self.init = self.root / "init.d"
        write_command(self.root / "bin", "rc-service", RC_SERVICE)
        write_command(self.root / "bin", "rc-update", RC_UPDATE)

    def install_tree(self, tree, running=True):
        (tree / "bin").mkdir(parents=True)
        (tree / "bin/urnetwork").write_text("old binary")
        self.init.write_text(init_script(tree / "bin/urnetwork"))
        if running:
            (self.root / "running").write_text("old binary")

    def run_script(self, script, **env):
        result = subprocess.run([SHELL, "-c", PRELUDE + script], text=True, capture_output=True,
                                env=dict(os.environ, ROOT=str(self.root), **env))
        self.output = result.stdout + result.stderr
        return result.returncode

    def running(self):
        """The binary the service runs, or None when it is stopped."""
        path = self.root / "running"
        return path.read_text() if path.exists() else None

    def service_command_exists(self):
        return Path(self.init.read_text().split('command="')[1].split('"')[0]).exists()


class Migration(FailedUpdate):
    def test_a_refused_state_link_changes_nothing(self):
        self.install_tree(self.legacy)
        (self.root / "disk").mkdir()
        (self.home / ".urnetwork").symlink_to(self.root / "disk")
        self.assertNotEqual(self.run_script("do_install\n"), 0, self.output)
        self.assertIn("OUTSIDE the home", self.output)
        self.assertTrue(self.legacy.exists(), self.output)
        self.assertFalse(self.tree.exists(), self.output)
        self.assertEqual(self.running(), "old binary")

    def test_the_old_tree_stays_until_the_service_uses_the_new_one(self):
        self.install_tree(self.legacy)
        # a run that ends right after the migration, like a failed download
        self.run_script("prepare_release() { exit 1; }\ndo_install\n")
        self.assertTrue(self.service_command_exists(), self.output)
        # and the next one, which finds the new tree already there
        self.run_script("prepare_release() { exit 1; }\ndo_install\n")
        self.assertTrue(self.service_command_exists(), self.output)

    def test_a_finished_install_removes_the_old_tree(self):
        self.install_tree(self.legacy)
        self.assertEqual(self.run_script("do_install\n"), 0, self.output)
        self.assertFalse(self.legacy.exists(), self.output)
        self.assertEqual(self.running(), "new binary")
        self.assertIn(str(self.tree), self.init.read_text())

    def test_a_service_left_running_keeps_its_old_tree(self):
        self.install_tree(self.legacy)
        self.assertEqual(self.run_script("operation=update\nFORCE=0\ndo_install\n"), 0, self.output)
        self.assertEqual(self.running(), "old binary")
        self.assertTrue(self.legacy.exists(), self.output)


class StateLink(FailedUpdate):
    def refused(self, home):
        return self.run_script("openrc_state_symlink_refused '%s'\n" % home) == 0

    def test_the_advice_keeps_the_login(self):
        disk = self.root / "disk"
        disk.mkdir()
        (self.home / ".urnetwork").symlink_to(disk)
        self.assertTrue(self.refused(self.home), self.output)
        self.assertIn("login", self.output)
        self.assertIn("cp -a '%s' '%s/.urnetwork'" % (disk, self.home), self.output)
        self.assertIn("bind mount", self.output)

    def test_an_unresolvable_link_names_the_missing_disk(self):
        # a link loop has no target to name
        (self.home / ".urnetwork").symlink_to(self.home / ".urnetwork")
        self.assertTrue(self.refused(self.home), self.output)
        self.assertIn("mount", self.output)
        self.assertNotIn("cp -a", self.output)

    def test_a_link_inside_a_linked_home_is_accepted(self):
        (self.home / "statedata").mkdir()
        (self.home / ".urnetwork").symlink_to(self.home / "statedata")
        linked = self.root / "linkedhome"
        linked.symlink_to(self.home)
        self.assertFalse(self.refused(linked), self.output)

    def test_a_link_outside_a_linked_home_is_refused(self):
        (self.root / "home2").mkdir()
        (self.home / ".urnetwork").symlink_to(self.root / "home2")
        linked = self.root / "linkedhome"
        linked.symlink_to(self.home)
        self.assertTrue(self.refused(linked), self.output)


class StoppedService(FailedUpdate):
    def test_a_full_disk_leaves_the_openrc_service_running(self):
        self.install_tree(self.tree)
        self.assertNotEqual(self.run_script("do_install\n", FAIL="stage"), 0)
        self.assertIn("Failed to stage provider binary", self.output)
        self.assertEqual(self.running(), "old binary", self.output)

    def test_a_failed_openrc_setup_leaves_the_service_running(self):
        for failure in ("finalize", "rc-update"):
            with self.subTest(failure):
                shutil.rmtree(self.root / "lib", ignore_errors=True)
                self.install_tree(self.tree)
                self.assertNotEqual(self.run_script("do_install\n", FAIL=failure), 0, self.output)
                self.assertEqual(self.running(), "old binary", self.output)
                self.assertEqual((self.tree / "bin/urnetwork").read_text(), "old binary")
                self.assertIn("The install did not finish. The provider service was put back.", self.output)

    def test_a_failed_openrc_setup_that_cannot_restore_says_so(self):
        self.install_tree(self.tree)
        self.assertNotEqual(self.run_script(r'''
mv() {
    case "$*" in
        *"urnetwork.old"*) echo "simulated restore failure" >&2; return 1 ;;
    esac
    command mv "$@"
}
do_install
''', FAIL="finalize"), 0)
        self.assertIsNone(self.running(), self.output)
        self.assertIn("The service is left stopped", self.output)
        self.assertIn("Could not restore the previous binary", self.output)
        self.assertNotIn("was put back", self.output)

    def test_a_failed_systemd_setup_after_the_swap_restores_the_old_binary(self):
        self.install_tree(self.tree)
        (self.root / "units").mkdir(exist_ok=True)
        (self.root / "units/urnetwork.service").write_text("[Service]\n")
        self.assertNotEqual(self.run_script(r'''
has_systemd=1
has_openrc=0
install_path="$openrc_install_root"
install_systemd_units() { [ "$1" = prepare ] || exit 1; }
stop_systemd_units() { systemctl --user disable --now urnetwork.service; systemd_units_stopped=1; provider_start_due=1; }
do_install
'''), 0, self.output)
        self.assertEqual(self.running(), "old binary", self.output)
        self.assertEqual((self.tree / "bin/urnetwork").read_text(), "old binary")
        self.assertFalse((self.tree / "bin/urnetwork.old").exists(), self.output)
        self.assertIn("The install did not finish. The provider service was put back.", self.output)

    def test_a_service_that_was_stopped_stays_stopped(self):
        self.install_tree(self.tree, running=False)
        self.assertNotEqual(self.run_script("do_install\n", FAIL="stage"), 0)
        self.assertIsNone(self.running(), self.output)

    def test_a_service_that_cannot_start_names_the_command(self):
        self.install_tree(self.tree)
        write_command(self.root / "bin", "rc-service", RC_SERVICE_CANNOT_START)
        self.assertNotEqual(self.run_script("do_install\n", FAIL="stage"), 0)
        self.assertIn("rc-service urnetwork start", self.output)

    def test_an_interrupt_restores_the_openrc_service(self):
        for failure in ("interrupt", "swapped-interrupt"):
            with self.subTest(failure):
                shutil.rmtree(self.root / "lib", ignore_errors=True)
                self.install_tree(self.tree)
                self.assertNotEqual(self.run_script("do_install\n", FAIL=failure), 0)
                self.assertEqual(self.running(), "old binary", self.output)
                self.assertEqual((self.tree / "bin/urnetwork").read_text(), "old binary")
                self.assertIn("The provider stays as it was.", self.output)

    def test_an_interrupt_that_cannot_restore_says_so(self):
        self.install_tree(self.tree)
        write_command(self.root / "bin", "rc-service", RC_SERVICE_CANNOT_START)
        self.assertNotEqual(self.run_script("do_install\n", FAIL="interrupt"), 0)
        self.assertNotIn("stays as it was", self.output)
        self.assertIn("rc-service urnetwork start", self.output)

    def test_an_interrupt_after_the_start_keeps_the_new_provider(self):
        self.install_tree(self.tree)
        self.assertNotEqual(self.run_script("do_install\n", FAIL="late-interrupt"), 0)
        self.assertEqual(self.running(), "new binary", self.output)
        self.assertNotIn("stays as it was", self.output)

    def test_a_full_disk_leaves_the_user_service_on(self):
        self.install_tree(self.tree)
        (self.root / "units").mkdir()
        (self.root / "units/urnetwork.service").write_text("[Service]\n")
        self.assertNotEqual(self.run_script(r'''
has_systemd=1
has_openrc=0
install_path="$openrc_install_root"
install_systemd_units() { :; }
stop_systemd_units() { systemctl --user disable --now urnetwork.service; systemd_units_stopped=1; provider_start_due=1; }
do_install
''', FAIL="stage"), 0)
        calls = (self.root / "systemctl-calls").read_text().splitlines()
        self.assertIn("--user disable --now urnetwork.service", calls)
        self.assertIn("--user start urnetwork.service", calls[calls.index("--user disable --now urnetwork.service"):])
        self.assertIn("--user enable urnetwork.service", calls)

    def test_stopping_the_user_service_marks_it_for_a_start(self):
        (self.root / "units").mkdir()
        (self.root / "units/urnetwork.service").write_text("[Service]\n")
        self.run_script(function("stop_systemd_units") + r'''
systemctl() { case "$*" in *is-active*) echo active ;; esac; }
stop_systemd_units
echo "due=${provider_start_due:-0}"
''')
        self.assertIn("due=1", self.output)

    def test_a_declined_prompt_leaves_the_user_service_alone(self):
        (self.root / "units").mkdir()
        (self.root / "units/urnetwork.service").write_text("[Service]\n")
        self.run_script(function("stop_systemd_units") + r'''
FORCE=0
systemctl() { echo "$*" >> "$ROOT/systemctl-calls"; case "$*" in *is-active*) echo active ;; esac; }
confirm_restart() { exit 1; }
has_systemd=1
user_unit_stopped=1
trap restart_stopped_provider EXIT
stop_systemd_units
''')
        self.assertEqual((self.root / "systemctl-calls").read_text().splitlines(),
                         ["--user is-active urnetwork.service"], self.output)


class Hint(FailedUpdate):
    def hint(self, *args):
        """Run the option parser on args, then the no-terminal refusal."""
        parser = SCRIPT[SCRIPT.index('\ntag="latest"\n'):SCRIPT.index('\n# If the default "install" was set above')]
        script = 'operation=install\nurnet_install_url=https://example.invalid/i.sh\n' + parser + \
            "\nFORCE=0\n" + function("confirm_restart") + "\nconfirm_restart\n"
        result = subprocess.run([SHELL, "-c", PRELUDE + script, "sh", *args], text=True, capture_output=True,
                                stdin=subprocess.DEVNULL, start_new_session=True,
                                env=dict(os.environ, ROOT=str(self.root)))
        self.assertNotEqual(result.returncode, 0)
        return result.stdout

    def test_the_command_keeps_the_options(self):
        for args, want in (
            ((), "sh -s -- -y)"),
            (("install", "-t", "v35.9"), "sh -s -- -y install -t v35.9)"),
            (("-i", "/opt/x", "install", "--system"), "sh -s -- -y -i /opt/x install --system)"),
            (("-i", "/opt/my provider's"), "sh -s -- -y -i '/opt/my provider'\\''s')"),
        ):
            with self.subTest(args=args):
                self.assertIn(want, self.hint(*args))


if __name__ == "__main__":
    unittest.main()
