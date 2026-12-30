package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// optimize never lowers what the operator has. A limit where more is better is
// written as the largest of our target, the live value and the configured one,
// and left out of our file when another sysctl file already sets at least our
// target. Anything else (timeouts, the port range) is left alone when the
// operator configured it.

// Variables so a test never reads the host's configuration.
var (
	linuxSysctlConfPath  = "/etc/sysctl.d/99-urnetwork.conf"
	linuxSysctlDirs      = extenderSysctlDirs
	linuxSysctlAdminDirs = []string{"/etc/sysctl.d", "/run/sysctl.d", "/usr/local/lib/sysctl.d"}
	linuxSysctlEtcConf   = extenderSysctlConf
)

var moreIsBetterSysctls = map[string]bool{
	"net.core.rmem_max":                  true,
	"net.core.wmem_max":                  true,
	"fs.file-max":                        true,
	"fs.inotify.max_user_watches":        true,
	"fs.inotify.max_user_instances":      true,
	"net.netfilter.nf_conntrack_max":     true,
	"net.netfilter.nf_conntrack_buckets": true,
}

const portRangeSysctl = "net.ipv4.ip_local_port_range"

// parseSysctlLine reads one line of a sysctl.conf(5) file.
func parseSysctlLine(line string) (key, value string, ok bool) {
	line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
	if strings.HasPrefix(line, ";") {
		return "", "", false
	}
	line = strings.TrimPrefix(line, "-") // systemd sysctl ignore-error prefix
	key, value, ok = strings.Cut(line, "=")
	key = strings.TrimSpace(key)
	if strings.HasPrefix(key, "/") {
		key = strings.ReplaceAll(strings.TrimPrefix(key, "/"), "/", ".")
	}
	return key, strings.TrimSpace(value), ok
}

// configuredSysctls returns what the sysctl files other than ours set. The last
// assignment applied wins.
func configuredSysctls(dirs []string) (map[string]string, error) {
	sp := &SystemPlatformConfigurer{ReadDir: os.ReadDir, SysctlDirs: dirs, SysctlConf: linuxSysctlEtcConf}
	paths, ok := sp.sysctlFiles()
	if !ok {
		return nil, fmt.Errorf("cannot list the sysctl directories %s", strings.Join(dirs, ", "))
	}
	set := map[string]string{}
	for _, path := range paths {
		if filepath.Base(path) == filepath.Base(linuxSysctlConfPath) {
			continue
		}
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if key, value, ok := parseSysctlLine(line); ok {
				set[key] = value
			}
		}
	}
	return set, nil
}

// largest returns the highest of the plain numbers given. Others are ignored.
func largest(first string, rest ...string) string {
	best, _ := strconv.ParseUint(first, 10, 64)
	out := first
	for _, s := range rest {
		if v, err := strconv.ParseUint(s, 10, 64); err == nil && v > best {
			best, out = v, s
		}
	}
	return out
}

// widenPortRange returns the range that covers both "low high" pairs.
func widenPortRange(current, target string) string {
	c, t := strings.Fields(current), strings.Fields(target)
	if len(c) != 2 || len(t) != 2 {
		return target
	}
	low, high := t[0], largest(t[1], c[1])
	if v, err := strconv.Atoi(c[0]); err == nil {
		if want, _ := strconv.Atoi(t[0]); v < want {
			low = c[0]
		}
	}
	return low + " " + high
}

type sysctlPlan struct {
	apply   [][]string // live writes, in order
	persist [][]string // lines of our sysctl.d file
}

// planSysctls decides what to write. live holds the current values, all what
// any other file sets, admin the same without the distribution's defaults, and
// ours the lines already in our file.
func planSysctls(targets [][]string, live, all, admin map[string]string, ours [][]string) sysctlPlan {
	var plan sysctlPlan
	targeted := map[string]bool{}
	for _, t := range targets {
		key, target := t[0], t[1]
		targeted[key] = true
		switch {
		case moreIsBetterSysctls[key]:
			want := largest(target, live[key], all[key])
			plan.apply = append(plan.apply, []string{key, want})
			if c, ok := all[key]; ok && largest(target, c) == c {
				fmt.Printf("optimize: %s is set to %s elsewhere; keeping it\n", key, c)
				continue
			}
			plan.persist = append(plan.persist, []string{key, largest(target, live[key])})
		default:
			if c, ok := admin[key]; ok {
				fmt.Printf("optimize: %s is set to %s by this host's configuration; leaving it\n", key, c)
				continue
			}
			if key == portRangeSysctl {
				target = widenPortRange(live[key], target)
			}
			plan.apply = append(plan.apply, []string{key, target})
			plan.persist = append(plan.persist, []string{key, target})
		}
	}
	// Lines the installer or an earlier run wrote for keys not written now.
	for _, o := range ours {
		key, value := o[0], o[1]
		if targeted[key] {
			continue
		}
		if moreIsBetterSysctls[key] {
			if c, ok := all[key]; ok && largest(value, c) == c {
				continue
			}
		} else if _, ok := admin[key]; ok {
			continue
		}
		plan.persist = append(plan.persist, o)
	}
	return plan
}

// ownSysctlLines returns the assignments in our sysctl.d file.
func ownSysctlLines() ([][]string, error) {
	b, err := os.ReadFile(linuxSysctlConfPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lines [][]string
	for _, line := range strings.Split(string(b), "\n") {
		if key, value, ok := parseSysctlLine(line); ok {
			lines = append(lines, []string{key, value})
		}
	}
	return lines, nil
}

// darwinValue is the macOS form of the same rule. A lower first port and a
// shorter msl are the better values there.
func darwinValue(key, current, target string) string {
	switch key {
	case "net.inet.ip.portrange.first", "net.inet.tcp.msl":
		c, cerr := strconv.Atoi(current)
		t, terr := strconv.Atoi(target)
		if cerr == nil && terr == nil && c < t {
			return current
		}
		return target
	}
	return largest(target, current)
}
