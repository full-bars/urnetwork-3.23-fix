package main

// Whether the state directory outlives this provider's container, or the
// machine's memory. The state directory is the device's identity: its
// provider key, its client credentials and its jwt. A start on an empty
// directory registers a new device, and the old device's history, reliability
// and earnings standing stay behind. A directory lost with its container makes
// every new container such a start, and nothing in the logs said why.
//
// The check reads only local facts. /.dockerenv, /run/.containerenv, the
// Kubernetes service environment and /proc/1/cgroup say whether this is an
// application container (Docker, Podman, Kubernetes), and
// /proc/self/mountinfo says which mount holds the state directory:
//   - In an application container the root filesystem belongs to the
//     container. A directory on it lasts as long as the container, and a new
//     container (an image update, docker compose up, docker run --rm) starts
//     empty. A volume or bind mount is a mount of its own.
//   - A tmpfs or ramfs, in a container or not, lasts until it is unmounted:
//     the container's stop, or the next reboot.
//   - A Docker or Podman anonymous volume (a volume named by 64 hex digits)
//     is kept by compose across recreation but made anew by each docker run.
//
// Systems that keep their root filesystem (LXC, systemd-nspawn, a virtual
// machine) are no application containers, and nothing is reported for them.
// Nothing here can tell a Kubernetes emptyDir from a persistent volume: both
// are mounts.

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Why the state directory is lost, or "" while it is kept.
const (
	// it is in an application container's own filesystem
	stateLostContainer = "container_filesystem"
	// it is on a tmpfs or ramfs
	stateLostMemory = "memory"
	// it is on a Docker or Podman anonymous volume
	stateLostAnonymousVolume = "anonymous_volume"
)

// The application containers the check knows.
const (
	containerDocker     = "docker"
	containerPodman     = "podman"
	containerKubernetes = "kubernetes"
	// a container runtime only the cgroup names (containerd, CRI-O)
	containerOther = "container"
)

// The image the fixes name, and the volume they create for the state
// directory (README.md, Docker Production-Ready).
const (
	stateContainerImage = "ghcr.io/full-bars/urnetwork-3.23-fix:latest"
	stateVolumeName     = "urnetwork_data"
)

// A Docker or Podman anonymous volume's directory, as a mount's root names it:
// <storage>/volumes/<64 hex digits>/_data.
var anonymousVolumePattern = regexp.MustCompile(`(^|/)volumes/[0-9a-f]{64}/_data$`)

// The facts of this host the check reads.
type hostFacts struct {
	// one of container*, or "" outside an application container
	container string
	// /proc/self/mountinfo, nil where there is none (off Linux)
	mountInfo []byte
}

// readHostFacts reads the facts below root, which is "/" outside tests, with
// getenv for the environment.
func readHostFacts(root string, getenv func(string) string) hostFacts {
	mountInfo, err := os.ReadFile(filepath.Join(root, "proc", "self", "mountinfo"))
	if err != nil {
		mountInfo = nil
	}
	return hostFacts{container: containerKind(root, getenv), mountInfo: mountInfo}
}

// containerKind names the application container this process runs in, or ""
// for none. Kubernetes comes first: its pods can carry another runtime's
// marker too.
func containerKind(root string, getenv func(string) string) string {
	exists := func(path string) bool {
		_, err := os.Lstat(filepath.Join(root, path))
		return err == nil
	}
	switch {
	case getenv("KUBERNETES_SERVICE_HOST") != "":
		return containerKubernetes
	case exists(".dockerenv"):
		return containerDocker
	case exists(filepath.Join("run", ".containerenv")):
		return containerPodman
	}
	// cgroup v1, and v2 outside a cgroup namespace, name the container's
	// cgroup. A namespaced v2 says only "0::/".
	cgroup, err := os.ReadFile(filepath.Join(root, "proc", "1", "cgroup"))
	if err != nil {
		return ""
	}
	switch {
	case bytes.Contains(cgroup, []byte("kubepods")):
		return containerKubernetes
	case bytes.Contains(cgroup, []byte("docker")):
		return containerDocker
	case bytes.Contains(cgroup, []byte("libpod")):
		return containerPodman
	case bytes.Contains(cgroup, []byte("containerd")), bytes.Contains(cgroup, []byte("crio")):
		return containerOther
	}
	return ""
}

// One mount of /proc/self/mountinfo.
type hostMount struct {
	// the directory of its filesystem the mount shows
	root       string
	mountPoint string
	fsType     string
}

// parseMountInfo reads /proc/self/mountinfo (proc(5)). Each line is the mount
// id, the parent id, major:minor, the root, the mount point, the mount options
// and optional fields up to a lone "-", then the filesystem type, the source
// and the superblock options. Paths escape space, tab, newline and backslash
// in octal (\040). A line of another shape is skipped.
func parseMountInfo(raw []byte) []hostMount {
	mounts := []hostMount{}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		separator := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				separator = i
				break
			}
		}
		if separator < 0 || len(fields) <= separator+1 {
			continue
		}
		mounts = append(mounts, hostMount{
			root:       unescapeMountPath(fields[3]),
			mountPoint: unescapeMountPath(fields[4]),
			fsType:     fields[separator+1],
		})
	}
	return mounts
}

// The path with mountinfo's octal escapes (\040) undone.
func unescapeMountPath(path string) string {
	if !strings.Contains(path, `\`) {
		return path
	}
	var unescaped strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] == '\\' && i+3 < len(path) {
			if value, err := strconv.ParseUint(path[i+1:i+4], 8, 8); err == nil {
				unescaped.WriteByte(byte(value))
				i += 3
				continue
			}
		}
		unescaped.WriteByte(path[i])
	}
	return unescaped.String()
}

// mountOf is the mount that holds path: of the mounts at path or one of its
// parents, the deepest, and of those at one point the last listed, which hides
// the earlier.
func mountOf(mounts []hostMount, path string) (hostMount, bool) {
	best := -1
	for i, mount := range mounts {
		within := mount.mountPoint == "/" || path == mount.mountPoint || strings.HasPrefix(path, strings.TrimSuffix(mount.mountPoint, "/")+"/")
		if !within {
			continue
		}
		if best < 0 || len(mounts[best].mountPoint) <= len(mount.mountPoint) {
			best = i
		}
	}
	if best < 0 {
		return hostMount{}, false
	}
	return mounts[best], true
}

// resolvedPath is path with the symbolic links of its deepest existing parent
// resolved, as mountinfo names it. A directory not made yet resolves through
// the parent that will hold it.
func resolvedPath(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest)
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

// Whether a state directory outlives its container or the machine's memory.
type statePersistence struct {
	// the state directory as configured
	dir string
	// one of container*, or ""
	container string
	// the mount holding dir, when the host lists its mounts
	mount   hostMount
	mounted bool
	// one of stateLost*, or "" while the directory is kept or nothing says it
	// isn't
	lost string
}

// assessStatePersistence decides from facts whether dir is lost with its
// container or the machine's memory.
func assessStatePersistence(facts hostFacts, dir string) statePersistence {
	persistence := statePersistence{dir: filepath.Clean(dir), container: facts.container}
	persistence.mount, persistence.mounted = mountOf(parseMountInfo(facts.mountInfo), resolvedPath(dir))
	if !persistence.mounted {
		return persistence
	}
	switch {
	case persistence.mount.fsType == "tmpfs" || persistence.mount.fsType == "ramfs":
		persistence.lost = stateLostMemory
	case facts.container == "":
	case persistence.mount.mountPoint == "/":
		persistence.lost = stateLostContainer
	case anonymousVolumePattern.MatchString(persistence.mount.root):
		persistence.lost = stateLostAnonymousVolume
	}
	return persistence
}

// stateFinding says what is wrong with how the provider runs here and the
// exact fix.
type stateFinding struct {
	Title   string
	Summary string
	Fix     string
}

// statePersistenceFinding is the finding for a state directory that is lost,
// nil for one that is kept.
func statePersistenceFinding(persistence statePersistence) *stateFinding {
	if persistence.lost == "" {
		return nil
	}
	standing := "and this device's history, reliability and earnings standing stay behind."
	finding := &stateFinding{}
	switch {
	case persistence.lost == stateLostMemory && persistence.container == "":
		finding.Title = "This device's identity is lost at every reboot"
		finding.Summary = fmt.Sprintf("The state directory %s is on a %s, in memory, so it is gone after the next reboot. The start after that registers a new device, %s", persistence.dir, persistence.mount.fsType, standing)
		finding.Fix = "Keep the state on a disk: set URNETWORK_STATE_DIR to a directory on a disk (the default is ~/.urnetwork), then sign in there once."
		return finding
	case persistence.lost == stateLostMemory:
		finding.Title = "This device's identity is lost when its container stops"
		finding.Summary = fmt.Sprintf("The state directory %s is on a %s, in memory, so it is gone once this container stops. The next start registers a new device, %s", persistence.dir, persistence.mount.fsType, standing)
	case persistence.lost == stateLostAnonymousVolume:
		finding.Title = "This device's identity is lost with its container"
		finding.Summary = fmt.Sprintf("The state directory %s is on an anonymous volume, which docker run makes anew for every container (docker run --rm removes it). A new container registers a new device, %s", persistence.dir, standing)
		finding.Fix = stateVolumeFix(persistence.container, persistence.dir, "Name the volume")
		return finding
	default:
		finding.Title = "This device's identity is lost with its container"
		finding.Summary = fmt.Sprintf("The state directory %s is in this container's own filesystem: no volume is mounted there. When this container is removed or recreated (an image update, docker compose up, docker run --rm), the next start registers a new device, %s", persistence.dir, standing)
	}
	finding.Fix = stateVolumeFix(persistence.container, persistence.dir, "Keep the state directory on a named volume")
	return finding
}

// The commands that put dir on a named volume in container, led by lead.
func stateVolumeFix(container string, dir string, lead string) string {
	if container == containerKubernetes {
		return lead + ": mount a PersistentVolumeClaim at " + dir + ", one for each pod (a StatefulSet's volumeClaimTemplates). An emptyDir is lost with its pod."
	}
	tool := "docker"
	if container == containerPodman {
		tool = "podman"
	}
	mount := stateVolumeName + ":" + fleetShellQuote(dir)
	return lead + ", one volume for each node. The first run signs in and saves the jwt to the volume:\n" +
		tool + " volume create " + stateVolumeName + "\n" +
		tool + " run -d --restart unless-stopped -e AUTH=authcode -e AUTHCODE=<auth_code> -v " + mount + " " + stateContainerImage + "\n" +
		"In compose.yaml, the service's volumes: [\"" + mount + "\"], and the top-level volumes: {" + stateVolumeName + ": {}}."
}

// framedFinding writes a finding for a person, as a block set off from the
// log lines around it.
func framedFinding(w io.Writer, finding *stateFinding) {
	rule := strings.Repeat("=", 78)
	fmt.Fprintln(w, rule)
	fmt.Fprintln(w, "WARNING: "+finding.Title)
	fmt.Fprintln(w, finding.Summary)
	if finding.Fix != "" {
		fmt.Fprintln(w, "Fix: "+strings.ReplaceAll(finding.Fix, "\n", "\n     "))
	}
	fmt.Fprintln(w, rule)
}

// checkStatePersistence tells the operator, in w, when the state directory is
// lost with its container or the machine's memory. It reads the host below
// root ("/" outside tests) and reports whether it wrote a warning.
func checkStatePersistence(w io.Writer, root string, getenv func(string) string, stateDir string) bool {
	if stateDir == "" {
		return false
	}
	finding := statePersistenceFinding(assessStatePersistence(readHostFacts(root, getenv), stateDir))
	if finding == nil {
		return false
	}
	framedFinding(w, finding)
	return true
}
