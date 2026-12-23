package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The 64 hex digits Docker names an anonymous volume by. Synthetic.
const testAnonymousVolume = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeHost lays out a host below a new directory: each file's path is
// relative to the root, and its text the file's content.
func fakeHost(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A mountinfo line (proc(5)) for a mount of root at mountPoint.
func testMountLine(id int, root string, mountPoint string, fsType string) string {
	escape := func(path string) string {
		return strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace(path)
	}
	return strings.Join([]string{
		strconv.Itoa(id), "1", "0:42", escape(root), escape(mountPoint),
		"rw,relatime", "shared:7", "master:1", "-", fsType, "synthetic-source", "rw",
	}, " ")
}

// The mount table of a Docker container: its overlay root, the hosts file
// Docker binds in, and any more lines.
func testContainerMounts(more ...string) string {
	lines := []string{
		testMountLine(101, "/", "/", "overlay"),
		testMountLine(102, "/var/lib/docker/containers/synthetic/hosts", "/etc/hosts", "ext4"),
		testMountLine(103, "/", "/dev/shm", "tmpfs"),
	}
	return strings.Join(append(lines, more...), "\n") + "\n"
}

// A state directory that does not exist yet, below a test's directory.
func testStateDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "urnetwork state")
}

func noTestEnv(string) string { return "" }

func TestMountInfoReadsFieldsAndEscapes(t *testing.T) {
	raw := testMountLine(101, "/", "/", "overlay") + "\n" +
		testMountLine(102, "/volumes/name with space/_data", "/srv/state dir", "ext4") + "\n" +
		"malformed line without a separator\n" +
		"103 1 0:42 / /short rw - \n"
	mounts := parseMountInfo([]byte(raw))
	if len(mounts) != 2 {
		t.Fatalf("mounts: %+v", mounts)
	}
	if mounts[1].root != "/volumes/name with space/_data" || mounts[1].mountPoint != "/srv/state dir" || mounts[1].fsType != "ext4" {
		t.Fatalf("escaped mount read as %+v", mounts[1])
	}
	if mount, ok := mountOf(mounts, "/srv/state dir/operators/a.example"); !ok || mount.mountPoint != "/srv/state dir" {
		t.Fatalf("the deepest mount holding a path: %+v", mount)
	}
	if mount, ok := mountOf(mounts, "/srv/state directory"); !ok || mount.mountPoint != "/" {
		t.Fatalf("a mount point is a whole path component, not a prefix: %+v", mount)
	}
	// a later mount at one point hides the earlier
	over := append(mounts, hostMount{root: "/", mountPoint: "/srv/state dir", fsType: "tmpfs"})
	if mount, _ := mountOf(over, "/srv/state dir"); mount.fsType != "tmpfs" {
		t.Fatalf("the later mount at one point: %+v", mount)
	}
}

// A state directory in a Docker container's own filesystem, with no volume
// mounted there, is lost with the container. The check reads it from
// /.dockerenv and the container's mount table and names the volume that keeps
// it.
func TestStateInContainerFilesystemIsLost(t *testing.T) {
	dir := testStateDir(t)
	root := fakeHost(t, map[string]string{
		".dockerenv":          "",
		"proc/self/mountinfo": testContainerMounts(),
	})
	facts := readHostFacts(root, noTestEnv)
	if facts.container != containerDocker {
		t.Fatalf("container %q", facts.container)
	}
	persistence := assessStatePersistence(facts, dir)
	if persistence.lost != stateLostContainer || persistence.mount.mountPoint != "/" {
		t.Fatalf("a state directory in the container's filesystem: %+v", persistence)
	}
	finding := statePersistenceFinding(persistence)
	if finding == nil {
		t.Fatal("no finding")
	}
	for _, want := range []string{dir, "no volume is mounted there", "registers a new device"} {
		if !strings.Contains(finding.Summary, want) {
			t.Errorf("summary lacks %q: %s", want, finding.Summary)
		}
	}
	mount := stateVolumeName + ":'" + dir + "'"
	for _, want := range []string{
		"docker volume create " + stateVolumeName,
		"-v " + mount + " " + stateContainerImage,
		"-e AUTH=authcode",
	} {
		if !strings.Contains(finding.Fix, want) {
			t.Errorf("fix lacks %q:\n%s", want, finding.Fix)
		}
	}
}

// A named volume, or a bind mount, at the state directory or above it
// outlives the container, so nothing is reported.
func TestStateOnVolumeIsKept(t *testing.T) {
	dir := testStateDir(t)
	for _, mountPoint := range []string{resolvedPath(dir), filepath.Dir(resolvedPath(dir))} {
		root := fakeHost(t, map[string]string{
			".dockerenv":          "",
			"proc/self/mountinfo": testContainerMounts(testMountLine(104, "/var/lib/docker/volumes/urnetwork_data/_data", mountPoint, "ext4")),
		})
		persistence := assessStatePersistence(readHostFacts(root, noTestEnv), dir)
		if persistence.lost != "" || persistence.mount.mountPoint != mountPoint {
			t.Fatalf("a state directory on a volume at %s: %+v", mountPoint, persistence)
		}
		if finding := statePersistenceFinding(persistence); finding != nil {
			t.Fatalf("a kept state directory reported %+v", finding)
		}
	}
}

// docker run makes an anonymous volume anew for each container, and the
// image declares VOLUME for the state directory, so a run without -v lands
// here.
func TestStateOnAnonymousVolumeIsLost(t *testing.T) {
	dir := testStateDir(t)
	root := fakeHost(t, map[string]string{
		".dockerenv":          "",
		"proc/self/mountinfo": testContainerMounts(testMountLine(104, "/var/lib/docker/volumes/"+testAnonymousVolume+"/_data", resolvedPath(dir), "ext4")),
	})
	persistence := assessStatePersistence(readHostFacts(root, noTestEnv), dir)
	if persistence.lost != stateLostAnonymousVolume {
		t.Fatalf("an anonymous volume: %+v", persistence)
	}
	finding := statePersistenceFinding(persistence)
	if finding == nil || !strings.Contains(finding.Summary, "anonymous volume") || !strings.Contains(finding.Fix, "Name the volume") {
		t.Fatalf("finding %+v", finding)
	}
	// a named volume's root has no 64 hex digits
	named := fakeHost(t, map[string]string{
		".dockerenv":          "",
		"proc/self/mountinfo": testContainerMounts(testMountLine(104, "/var/lib/docker/volumes/urnetwork_data/_data", resolvedPath(dir), "ext4")),
	})
	if got := assessStatePersistence(readHostFacts(named, noTestEnv), dir); got.lost != "" {
		t.Fatalf("a named volume: %+v", got)
	}
}

func TestStateOnTmpfsIsLostInAndOutOfContainers(t *testing.T) {
	dir := testStateDir(t)
	mounts := testMountLine(101, "/", "/", "ext4") + "\n" + testMountLine(104, "/", resolvedPath(dir), "tmpfs") + "\n"
	for name, files := range map[string]map[string]string{
		"host":      {"proc/self/mountinfo": mounts},
		"container": {".dockerenv": "", "proc/self/mountinfo": mounts},
	} {
		persistence := assessStatePersistence(readHostFacts(fakeHost(t, files), noTestEnv), dir)
		if persistence.lost != stateLostMemory {
			t.Fatalf("%s: tmpfs: %+v", name, persistence)
		}
		finding := statePersistenceFinding(persistence)
		if finding == nil || !strings.Contains(finding.Summary, "tmpfs") {
			t.Fatalf("%s: finding %+v", name, finding)
		}
	}
}

// A machine that keeps its root filesystem (a virtual machine, LXC) is no
// application container, so a state directory on its root is kept.
func TestStateOnPlainHostIsKept(t *testing.T) {
	dir := testStateDir(t)
	root := fakeHost(t, map[string]string{"proc/self/mountinfo": testMountLine(101, "/", "/", "ext4") + "\n"})
	facts := readHostFacts(root, noTestEnv)
	if facts.container != "" {
		t.Fatalf("container %q", facts.container)
	}
	if persistence := assessStatePersistence(facts, dir); persistence.lost != "" {
		t.Fatalf("plain host: %+v", persistence)
	}
	// no mountinfo at all (not Linux): nothing is reported
	none := readHostFacts(t.TempDir(), noTestEnv)
	if persistence := assessStatePersistence(none, dir); persistence.lost != "" || persistence.mounted {
		t.Fatalf("no mount table: %+v", persistence)
	}
}

func TestContainerKindMarkers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		env   map[string]string
		want  string
	}{
		{"docker marker", map[string]string{".dockerenv": ""}, nil, containerDocker},
		{"podman marker", map[string]string{"run/.containerenv": ""}, nil, containerPodman},
		{"kubernetes env first", map[string]string{".dockerenv": ""}, map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"}, containerKubernetes},
		{"cgroup v1 docker", map[string]string{"proc/1/cgroup": "12:cpu:/docker/abc\n"}, nil, containerDocker},
		{"cgroup kubepods", map[string]string{"proc/1/cgroup": "0::/kubepods/besteffort/pod1\n"}, nil, containerKubernetes},
		{"cgroup containerd", map[string]string{"proc/1/cgroup": "0::/system.slice/containerd.service\n"}, nil, containerOther},
		{"namespaced cgroup v2 says nothing", map[string]string{"proc/1/cgroup": "0::/\n"}, nil, ""},
		{"nothing", nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string { return tc.env[key] }
			if got := containerKind(fakeHost(t, tc.files), getenv); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKubernetesFixNamesAClaim(t *testing.T) {
	dir := testStateDir(t)
	root := fakeHost(t, map[string]string{"proc/self/mountinfo": testContainerMounts()})
	getenv := func(key string) string {
		if key == "KUBERNETES_SERVICE_HOST" {
			return "10.0.0.1"
		}
		return ""
	}
	var out bytes.Buffer
	if !checkStatePersistence(&out, root, getenv, dir) {
		t.Fatal("no warning for a pod's own filesystem")
	}
	if text := out.String(); !strings.Contains(text, "PersistentVolumeClaim") || strings.Contains(text, "docker volume create") {
		t.Fatalf("kubernetes fix:\n%s", text)
	}
}

func TestCheckStatePersistenceWritesOneFramedBlock(t *testing.T) {
	dir := testStateDir(t)
	root := fakeHost(t, map[string]string{".dockerenv": "", "proc/self/mountinfo": testContainerMounts()})
	var out bytes.Buffer
	if !checkStatePersistence(&out, root, noTestEnv, dir) {
		t.Fatal("no warning")
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	rule := strings.Repeat("=", 78)
	if lines[0] != rule || lines[len(lines)-1] != rule {
		t.Fatalf("not framed:\n%s", out.String())
	}
	if !strings.HasPrefix(lines[1], "WARNING: ") || !strings.Contains(out.String(), "Fix: ") {
		t.Fatalf("block:\n%s", out.String())
	}

	// nothing to say on a kept directory, and nothing written
	var quiet bytes.Buffer
	kept := fakeHost(t, map[string]string{"proc/self/mountinfo": testMountLine(101, "/", "/", "ext4") + "\n"})
	if checkStatePersistence(&quiet, kept, noTestEnv, dir) || quiet.Len() != 0 {
		t.Fatalf("wrote for a kept directory: %q", quiet.String())
	}
	if checkStatePersistence(&quiet, root, noTestEnv, "") || quiet.Len() != 0 {
		t.Fatalf("wrote for an empty directory: %q", quiet.String())
	}
}
