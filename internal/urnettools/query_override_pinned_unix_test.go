//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The queue and the older per-setting files are read through the pinned state
// directory: a link that leads out of it is not followed.
func TestQueryControlOverrideIgnoresLinkedFiles(t *testing.T) {
	for name, content := range map[string]string{
		"pending_overrides.json": `[{"op":"set","key":"node_name","value":"elsewhere"}]`,
		"node_name":              "elsewhere",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			if value, source, found, err := queryControlOverride(Provider{StateDir: dir}, "node_name"); err != nil || found {
				t.Fatalf("got (%q, %q, %v, %v), want not found", value, source, found, err)
			}
		})
	}
}

// A FIFO at either name must not hold the tool.
func TestQueryControlOverrideDoesNotWaitOnAFifo(t *testing.T) {
	for _, name := range []string{"pending_overrides.json", "node_name"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fifo := filepath.Join(dir, name)
			if err := unix.Mkfifo(fifo, 0o600); err != nil {
				t.Skipf("no FIFO here: %v", err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				queryControlOverride(Provider{StateDir: dir}, "node_name")
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				// let the blocked open return so the test leaves nothing behind
				if f, err := os.OpenFile(fifo, os.O_RDWR, 0); err == nil {
					f.Close()
				}
				t.Fatal("the FIFO held the query")
			}
		})
	}
}
