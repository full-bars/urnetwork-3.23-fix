package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A refused queued override must show as a warning row in status, so the
// operator who queued it sees that it never applied and why.
func TestStatusRowReportsRejectedOverrides(t *testing.T) {
	dir := t.TempDir()
	body := `[{"op":"set","key":"h3","value":"auto","reason":"h3: must be off, direct, on, a positive proxy count, or all","at":"2026-12-08T00:00:00Z"}]`
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	d := collectStatusData(Provider{StateDir: dir})
	var found bool
	for _, row := range d.Rows {
		if row.Name != "Rejected overrides" {
			continue
		}
		found = true
		if row.Level != statusWarn {
			t.Fatalf("row level = %v, want a warning", row.Level)
		}
		if !strings.Contains(row.Text, "1 queued override(s) rejected") || !strings.Contains(row.Text, rejectedPendingOverridesFile) {
			t.Fatalf("row text = %q, want the count and the file name", row.Text)
		}
	}
	if !found {
		t.Fatalf("no Rejected overrides row in %+v", d.Rows)
	}
}

// A box with nothing rejected gets no row, so the normal summary is unchanged.
func TestStatusRowAbsentWithoutRejections(t *testing.T) {
	dir := t.TempDir()
	d := collectStatusData(Provider{StateDir: dir})
	for _, row := range d.Rows {
		if row.Name == "Rejected overrides" {
			t.Fatalf("unexpected row on a clean box: %+v", row)
		}
	}
}
