//go:build unix

package urnettools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func diagDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestDiagRootStuckBundleDoesNotFollowDiagSymlink: a diag directory that is
// a symlink gets nothing written behind it.
func TestDiagRootStuckBundleDoesNotFollowDiagSymlink(t *testing.T) {
	diagActAsRoot(t)
	stubDiagLogs(t, "recent log line\n", "test stub")
	base := diagRealTempDir(t)
	state, other, work := filepath.Join(base, "state"), filepath.Join(base, "other"), filepath.Join(base, "work")
	for _, d := range []string{state, other, work} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	diagSymlink(t, other, filepath.Join(state, "diag"))
	t.Chdir(work)

	out, _, err := runDiagForTest(t, []string{"--share"}, Provider{Unit: "urnetwork.service", StateDir: state})
	if err != nil {
		t.Fatalf("stuck collection: %v", err)
	}
	if got := diagDirNames(t, other); len(got) != 0 {
		t.Fatalf("files were written behind the symlink: %v", got)
	}
	if got := diagDirNames(t, work); len(got) != 2 {
		t.Fatalf("working directory has %v, want the bundle and its share archive", got)
	}
	if !strings.Contains(out, "could not use "+filepath.Join(state, "diag")) {
		t.Errorf("output does not say why the bundle is elsewhere:\n%s", out)
	}
}

// TestDiagReplyDirOutsideStateDirIsNotUsed: the bundle path in the
// provider's reply only counts when it names a bundle in the state directory.
func TestDiagReplyDirOutsideStateDirIsNotUsed(t *testing.T) {
	diagActAsRoot(t)
	stubDiagLogs(t, "recent log line\n", "test stub")
	other := diagRealTempDir(t)
	b, err := json.Marshal(diagReply{Dir: other, Files: []string{"summary.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := fakeDiagProvider(t, controlResponse{OK: true, Value: string(b)}, 0)
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag: %v", err)
	}
	if got := diagDirNames(t, other); len(got) != 0 {
		t.Fatalf("files were written outside the state directory: %v", got)
	}
	if !strings.Contains(out, "is not a bundle in") {
		t.Errorf("output does not explain the refusal:\n%s", out)
	}
}

// TestDiagPrintsOpenedBundlePath: the printed bundle path is the directory
// opened under the state directory, not a different prefix from the reply.
func TestDiagPrintsOpenedBundlePath(t *testing.T) {
	diagActAsRoot(t)
	stubDiagLogs(t, "recent log line\n", "test stub")
	b, err := json.Marshal(diagReply{Dir: "/elsewhere/diag/20261215T120000Z", Files: []string{"summary.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	stateDir := fakeDiagProvider(t, controlResponse{OK: true, Value: string(b)}, 0)
	if err := os.MkdirAll(filepath.Join(stateDir, "diag", "20261215T120000Z"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: stateDir, Running: true})
	if err != nil {
		t.Fatalf("diag: %v", err)
	}
	want := "Diagnostic bundle: " + filepath.Join(stateDir, "diag", "20261215T120000Z")
	if !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "/elsewhere/diag") {
		t.Errorf("output repeats the reply prefix:\n%s", out)
	}
}

// TestDiagBundleWritesStayInTheOpenedDirectory: once a bundle is open, putting
// a symlink at its path does not redirect a write or the share archive.
func TestDiagBundleWritesStayInTheOpenedDirectory(t *testing.T) {
	stubDiagLogs(t, "recent log line\n", "test stub")
	base := diagRealTempDir(t)
	state, other := filepath.Join(base, "state"), filepath.Join(base, "other")
	for _, d := range []string{filepath.Join(state, "diag", "20261215T120000Z"), filepath.Join(other, "20261215T120000Z")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	diagActAsRoot(t)
	p := Provider{StateDir: state}
	bundle, err := openDiagReplyBundle(p, "/elsewhere/diag/20261215T120000Z")
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.Close()
	moved := filepath.Join(state, "moved")
	if err := os.Rename(filepath.Join(state, "diag"), moved); err != nil {
		t.Fatal(err)
	}
	diagSymlink(t, other, filepath.Join(state, "diag"))

	if notes := collectToolSideLogs(p, bundle.dir); len(notes) != 0 {
		t.Fatalf("notes: %v", notes)
	}
	if err := writeDiagVitalsFile(bundle.dir, "vitals\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := buildShareArchive(bundle); err != nil {
		t.Fatal(err)
	}
	if got := diagDirNames(t, filepath.Join(other, "20261215T120000Z")); len(got) != 0 {
		t.Errorf("bundle files landed behind the symlink: %v", got)
	}
	if got := diagDirNames(t, other); len(got) != 1 {
		t.Errorf("the share archive landed behind the symlink: %v", got)
	}
	if got := diagDirNames(t, filepath.Join(moved, "20261215T120000Z")); len(got) != 3 {
		t.Errorf("bundle has %v, want logs.txt, tool-notes.txt and vitals.txt", got)
	}
}

// TestDiagBundleFileRefusesExistingName: a name that already exists, in any
// form, is neither written nor given a new owner.
func TestDiagBundleFileRefusesExistingName(t *testing.T) {
	base := diagRealTempDir(t)
	victim := filepath.Join(base, "victim")
	diagWriteTestFile(t, victim, "keep\n")
	diagSymlink(t, victim, filepath.Join(base, "vitals.txt"))
	h, err := openStateDirHandle(base)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if err := writeDiagVitalsFile(h, "new\n"); err == nil {
		t.Error("a symlink at the file name was accepted")
	}
	if got, _ := os.ReadFile(victim); string(got) != "keep\n" {
		t.Errorf("the symlink target now holds %q", got)
	}
}
