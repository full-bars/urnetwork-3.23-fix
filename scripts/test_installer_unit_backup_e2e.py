#!/usr/bin/env python3
"""Exercise installer preflight and systemd backup failures offline."""
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

INSTALLER = Path(__file__).resolve().parent / "Provider_Install_Linux.sh"
# run the installer code with dash where it is installed, as Debian and Ubuntu do
SHELL = shutil.which("dash") or "sh"


def function(script, name):
    start = script.index(name + " ()\n{\n")
    end = script.index("\n}\n", start) + 3
    return script[start:end]


def preflight(script):
    return script[script.index("release_bytes() {"):script.index("# End release preflight")]


BASE = r'''
install_path="$ROOT/install"
systemd_userdir="$ROOT/units"
systemd_service="$systemd_userdir/urnetwork.service"
systemd_update_service="$systemd_userdir/urnetwork-update.service"
systemd_update_timer="$systemd_userdir/urnetwork-update.timer"
script_rundir="$ROOT"
tag=vtest
operation=update
has_systemd=1
has_openrc=0
arch=amd64
api_base=mock
urnet_dl_base=mock
urnet_github_dl_base=mock
URNETWORK_NO_DOWNLOAD_TARBALL=''
update_timer_oncalendar=daily
pr_info() { fmt="$1"; shift; printf "INFO: $fmt\n" "$@"; }
pr_warn() { :; }
pr_err() { fmt="$1"; shift; printf "ERROR: $fmt\n" "$@"; }
openrc_maybe_redirect_install_path() { :; }
install_downloader() { :; }
install_json_parser() { :; }
func_root_guard() { :; }
get_version_from_api_response() { printf vtest; }
get_release_date_from_api_response() { printf 1; }
network_fetch() { printf '{}'; }
release_lists_asset() { return 0; }
get_asset_digest_from_api_response() { :; }
systemctl() { printf '%s\n' "$*" >> "$ROOT/systemctl-calls"; }
stop_systemd_units() { systemctl --user stop urnetwork.service; systemd_units_stopped=1; }
sanitize_restart_dropins() { :; }
ensure_extender_cap() { :; }
report_extender_port() { :; }
offer_extender_capability() { :; }
'''


class WorkDirectory(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        for name in ("disk", "ram", "install/bin", "explicit temp"):
            (self.root / name).mkdir(parents=True)
        self.binary = self.root / "install/bin/urnetwork"
        self.binary.write_bytes(b"old")

    def run_install(self, *, override="", disk=2, parent=2, ram=1, remaining=3,
                    tool=True, failure="", metadata=True, unknown=False):
        with tarfile.open(self.root / "fixture", "w:gz") as archive:
            files = {"linux/amd64/provider": 2048, "linux/arm/provider": 8000,
                     "windows/amd64/provider.exe": 9000}
            if failure == "missing-provider":
                del files["linux/amd64/provider"]
            if tool:
                files["urnet-tools"] = 1024
            for name, size in files.items():
                member = tarfile.TarInfo(name)
                member.size = size
                archive.addfile(member, io.BytesIO(bytes(size)))
        # Pad to a whole KiB so df can report exact equality.
        with (self.root / "fixture").open("ab") as f:
            f.write(bytes(2048 - f.tell()))
        script = INSTALLER.read_text()
        helpers = preflight(script).replace('set -- /var/tmp "$(dirname "$install_path")" /tmp',
                                            'set -- "$ROOT/disk" "$(dirname "$install_path")" "$ROOT/ram"')
        harness = BASE + helpers + function(script, "do_install") + function(script, "restore_user_service") + function(script, "install_interrupted") + r"""
install_logo() { :; }
pr_warn() { fmt=$1; shift; printf "$fmt\n" "$@"; }
network_fetch() { printf '%s' "$META"; }
curl() { echo HEAD >> "$ROOT/log"; printf 'HTTP/1.1 302\r\nContent-Length: 10\r\nHTTP/2 200\r\nContent-Length: 2048\r\n'; }
download_asset() { echo "download $2" >> "$ROOT/log"; command cp "$ROOT/fixture" "$2"; }
df() {
    case "$2" in
        "$ROOT/disk/"*) [ "$UNKNOWN" = False ] || return 1; n=$DISK ;;
        "$ROOT/ram/"*) n=$RAM ;;
        *) n=$PARENT ;;
    esac
    if [ -f "$2/provider.tar.gz" ]; then
        case "$2" in "$ROOT/disk/"*) n=$REMAINING ;; *) n=3 ;; esac
    fi
    printf 'header\nfs 100 1 %s 1%% /\n' "$n"
}
mktemp() {
    case "$2" in "$ROOT/disk/"*) [ "$FAILURE" != denied ] || return 1 ;; esac
    command mktemp "$@"
}
tar() {
    if [ "$1" = -xzf ]; then
        echo extract >> "$ROOT/log"
        if [ "$FAILURE" = interrupt ]; then kill -TERM "$$"; fi
        if [ "$FAILURE" = partial ]; then echo incomplete > "$4/provider"; return 1; fi
    elif [ "$FAILURE" = corrupt ]; then return 1
    fi
    command tar "$@"
}
install_systemd_units() {
    [ -s "$bin_program" ] && [ ! -e "$tarball" ] && [ ! -e "$workdir/windows" ] &&
        [ ! -e "$workdir/linux/arm" ] || exit 9
    if [ -f "$workdir/urnet-tools" ]; then echo tool >> "$ROOT/log"; fi
    echo ready >> "$ROOT/log"
    exit 0
}
do_install
"""
        asset = {"name": "urnetwork-provider-vtest.tar.gz"}
        if metadata:
            asset["size"] = 2048
        meta = json.dumps({"assets": [{"name": "other", "size": 999999}, asset]})
        env = dict(os.environ, ROOT=str(self.root), META=meta, DISK=str(disk),
                   PARENT=str(parent), RAM=str(ram), REMAINING=str(remaining),
                   FAILURE=failure, UNKNOWN=str(unknown),
                   TMPDIR=str(self.root / override) if override else "")
        log = self.root / "log"
        log.write_text("")
        result = subprocess.run([SHELL, "-c", harness], env=env, text=True, capture_output=True)
        self.assertEqual(self.binary.read_bytes(), b"old")
        self.assertFalse((self.root / "systemctl-calls").exists())
        self.assertFalse(list(self.root.rglob("urnetwork.*")))
        self.log = log.read_text()
        self.output = result.stdout + result.stderr
        self.assertEqual(result.returncode == 0, "ready" in self.log, self.output)
        return result.returncode

    def test_exact_boundaries_and_selection(self):
        self.assertEqual(self.run_install(), 0, self.output)
        self.assertIn("/disk/", self.log)
        self.assertIn("tool", self.log)
        self.assertNotIn("HEAD", self.log)
        self.assertIn("below 1 GiB", self.output)
        self.assertEqual(self.run_install(tool=False, remaining=2, metadata=False), 0, self.output)
        self.assertIn("HEAD", self.log)
        self.assertNotIn("tool", self.log)

    def test_one_kib_short_and_relocation(self):
        self.assertNotEqual(self.run_install(disk=1, parent=1), 0)
        self.assertNotIn("download", self.log)
        for path in ("disk", "ram", ""):
            self.assertIn(str(self.root / path) + " has 1024 bytes", self.output)
        self.assertIn("requires 2048 bytes", self.output)
        self.assertIn("TMPDIR", self.output)
        self.assertEqual(self.run_install(remaining=2), 0, self.output)
        self.assertIn("requires 3072 bytes", self.output)
        self.assertEqual(self.log.count("download"), 2)
        self.assertEqual(self.log.count("extract"), 1)

    def test_binding_override(self):
        self.assertEqual(self.run_install(override="explicit temp"), 0, self.output)
        self.assertIn("explicit temp/", self.log)
        for path in ("missing", "ram"):
            self.assertNotEqual(self.run_install(override=path), 0)
            self.assertIn("binding", self.output)
            self.assertNotIn("download", self.log)

    def test_unknown_or_unwritable(self):
        for options in (dict(unknown=True), dict(failure="denied")):
            self.assertEqual(self.run_install(**options), 0, self.output)
            self.assertNotIn("/disk/", self.log)
        self.assertEqual(self.run_install(unknown=True, parent=1), 0, self.output)
        self.assertIn("unknown", self.output)
        self.assertIn("/disk/", self.log)

    def test_tar_errors_are_terminal(self):
        for stage in ("corrupt", "partial", "missing-provider"):
            self.assertNotEqual(self.run_install(failure=stage), 0)
            self.assertEqual(self.log.count("download"), 1)
            self.assertIn("provider.tar.gz", self.output)

    def test_signal_cleans_up(self):
        self.assertNotEqual(self.run_install(failure="interrupt"), 0)
        self.assertEqual(self.log.count("extract"), 1)

    def test_bsd_flat_archive_and_metadata(self):
        script = INSTALLER.with_name("Provider_Install_FreeBSD.sh").read_text()
        scan = script[script.index("release_asset_scan() {"):]
        harness = scan[:scan.index("\n}") + 2] + "\n" + preflight(script) + r"""
release_json='{"assets":[{"name":"other","size":1},{"size":345,"name":"flat","uploader":{"size":9}}]}'
provider_asset=flat
curl() { exit 1; }
release_bytes primary mirror
tar() {
    printf '%s\n' '-rwxr-xr-x  0 user group 120 Dec 21 12:00 provider' \
        '-rwxr-xr-x  0 user group 12 Dec 21 12:00 urnet-tools'
}
selected_members freebsd/amd64 1
"""
        result = subprocess.run([SHELL, "-c", harness], text=True, capture_output=True)
        self.assertEqual(result.stdout, "345\n132 provider urnet-tools\n", result.stderr)

    def test_standalone_scripts_share_preflight(self):
        for name in ("Mac", "FreeBSD", "OpenBSD"):
            other = INSTALLER.with_name(f"Provider_Install_{name}.sh")
            self.assertEqual(preflight(INSTALLER.read_text()), preflight(other.read_text()))


class UnitBackupEndToEnd(unittest.TestCase):
    def test_failed_backup_does_not_replace_binary_or_unit(self):
        script = INSTALLER.read_text()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "install/bin").mkdir(parents=True)
            (root / "units").mkdir()
            binary = root / "install/bin/urnetwork"
            unit = root / "units/urnetwork.service"
            binary.write_text("old binary")
            unit.write_text("[Service]\nType=simple\n")
            (root / "units/urnetwork.service.old").write_text("stale backup")
            harness = BASE + preflight(script) + r'''
download_asset() { printf payload > "$2"; }
release_bytes() { echo 1; }
selected_members() { echo "10 linux/amd64/provider"; }
tar() { workdir=$4; mkdir -p "$workdir/linux/amd64"; printf 'new binary' > "$workdir/linux/amd64/provider"; }
cp() {
    case "$*" in *"$systemd_service "*"$systemd_service.backup."*) printf 'injected unit copy failure\n' >&2; return 1;; esac
    command cp "$@"
}
''' + function(script, "install_systemd_units") + "\n" + function(script, "do_install") + function(script, "restore_user_service") + function(script, "install_interrupted") + "\ndo_install\n"
            result = subprocess.run([SHELL, "-c", harness], env=dict(os.environ, ROOT=tmp), text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn("Could not back up the previous systemd unit", result.stdout)
            self.assertIn("cp -p '" + str(unit) + "' '" + str(unit) + ".old'", result.stdout)
            self.assertEqual(binary.read_text(), "old binary", result.stdout + result.stderr)
            self.assertEqual(unit.read_text(), "[Service]\nType=simple\n")
            self.assertFalse((root / "systemctl-calls").exists())
            self.assertEqual((root / "units/urnetwork.service.old").read_text(), "stale backup")


if __name__ == "__main__":
    unittest.main()
