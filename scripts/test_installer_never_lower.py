#!/usr/bin/env python3
"""The optimizer must never lower a limit the operator has.

Every command that could touch the host is a shell stub, and every path is in a
temporary directory.
"""
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from installer_testlib import DASH

INSTALLER = Path(__file__).with_name("Provider_Install_Linux.sh")


def helpers():
    script = INSTALLER.read_text()
    start = script.index("# The optimizer never lowers what the operator has.")
    return script[start:script.index("\ndo_session ()\n{\n", start)]


STUBS = r"""
pr_info() { f="$1"; shift; printf "$f\n" "$@"; }
pr_warn() { pr_info "$@"; }
sysctl() {
    if [ "$1" = -n ]; then cat "$LIVE/$2" 2>/dev/null; else echo "$2" >> "$CALLS"; fi
}
"""

TARGETS = """net.netfilter.nf_conntrack_max = 2097152
fs.file-max = 2097152
net.ipv4.tcp_fin_timeout = 10
net.ipv4.ip_local_port_range = 1024 65535"""


class NeverLower(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        for name in ("etc", "usr", "live"):
            (self.root / name).mkdir()
        self.conf = self.root / "etc" / "99-urnetwork.conf"
        self.calls = self.root / "calls"

    def run_sh(self, body, *args):
        env = {
            "PATH": os.environ["PATH"],
            "HOME": str(self.root),
            "LIVE": str(self.root / "live"),
            "CALLS": str(self.calls),
            "SYSCTL_DIRS": f"{self.root}/etc {self.root}/usr",
            "SYSCTL_ADMIN_DIRS": f"{self.root}/etc",
            "SYSCTL_ETC_CONF": str(self.root / "sysctl.conf"),
        }
        result = subprocess.run([DASH, "-c", STUBS + helpers() + body, "sh", *args],
                                env=env, text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result.stdout

    def write(self):
        self.run_sh('installer_write_sysctl_config "$1" "$2"\n', str(self.conf), TARGETS)
        return self.conf.read_text().splitlines()

    def live(self, key, value):
        (self.root / "live" / key).write_text(value + "\n")

    def calls_text(self):
        return self.calls.read_text() if self.calls.exists() else ""

    def test_higher_value_in_an_earlier_sorting_file_is_kept_and_restored(self):
        (self.root / "etc" / "99-network.conf").write_text("net.netfilter.nf_conntrack_max=8388608\n")
        self.live("net.netfilter.nf_conntrack_max", "262144")
        conf = self.write()
        self.assertFalse([l for l in conf if l.startswith("net.netfilter.nf_conntrack_max")], conf)
        self.assertIn("net.netfilter.nf_conntrack_max=8388608", self.calls_text())

    def test_higher_live_value_is_written_back(self):
        self.live("fs.file-max", "9223372036854775807")
        self.assertIn("fs.file-max = 9223372036854775807", self.write())

    def test_low_values_are_raised_over_distribution_defaults(self):
        (self.root / "usr" / "50-default.conf").write_text("fs.file-max=65536\nnet.ipv4.tcp_fin_timeout=60\n")
        conf = self.write()
        self.assertIn("fs.file-max = 2097152", conf)
        self.assertIn("net.ipv4.tcp_fin_timeout = 10", conf)

    def test_operator_timeout_and_port_range_are_left_alone(self):
        (self.root / "etc" / "10-mine.conf").write_text("net.ipv4.ip_local_port_range = 20000 30000\n")
        (self.root / "sysctl.conf").write_text("# mine\nnet.ipv4.tcp_fin_timeout=30\n")
        conf = "\n".join(self.write())
        self.assertNotIn("ip_local_port_range", conf)
        self.assertNotIn("tcp_fin_timeout", conf)

    def test_keys_from_an_earlier_run_stay(self):
        self.conf.write_text("net.core.rmem_max = 134217728\n")
        self.assertIn("net.core.rmem_max = 134217728", self.write())

    def test_nofile_keeps_a_higher_limit(self):
        unit = self.root / "urnetwork.service"
        unit.write_text("[Service]\nLimitNOFILE=4000000:4000000\n")
        out = self.run_sh('installer_highest_nofile 1048576 "$1"\n', str(unit))
        self.assertEqual(out.strip(), "4000000")
        unit.write_text("[Service]\nLimitNOFILE=1024\n")
        out = self.run_sh('installer_highest_nofile 1048576 "$1"\n', str(unit))
        self.assertEqual(out.strip(), "1048576")

    def test_rc_ulimit_keeps_a_higher_limit_and_other_flags(self):
        conf = self.root / "urnetwork"
        for before, after in (
            ('rc_ulimit="-n 2000000 -l 64"\n', 'rc_ulimit="-n 2000000 -l 64"\n'),
            ('rc_ulimit="-n 1024 -l 64"\n', 'rc_ulimit="-n 1048576 -l 64"\n'),
            ('rc_ulimit="-l 64"\n', 'rc_ulimit="-l 64 -n 1048576"\n'),
        ):
            conf.write_text(before)
            self.run_sh('installer_set_rc_ulimit "$1" 1048576\n', str(conf))
            self.assertEqual(conf.read_text(), after)


if __name__ == "__main__":
    unittest.main()
