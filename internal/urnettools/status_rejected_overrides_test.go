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
		if !strings.Contains(row.Text, "1 at startup") || !strings.Contains(row.Text, rejectedPendingOverridesFile) {
			t.Fatalf("row text = %q, want the count and the file name", row.Text)
		}
	}
	if !found {
		t.Fatalf("no Rejected overrides row in %+v", d.Rows)
	}
}

// The summary renderer clips every row at 80 columns, so the count text must
// leave room for the whole file name: a row ending in
// "see pending_overrides.reject" sends the operator to a file that is not
// there.
func TestStatusSummaryRowKeepsFilenameAt80Columns(t *testing.T) {
	dir := t.TempDir()
	body := `[{"op":"set","key":"h3","value":"auto","reason":"h3: must be off, direct, on, a positive proxy count, or all","at":"2026-12-08T00:00:00Z"}]`
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	d := collectStatusData(Provider{StateDir: dir})
	var buf strings.Builder
	if err := renderStatusRows(&buf, d.Rows, 80, false); err != nil {
		t.Fatal(err)
	}
	var row string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "Rejected overrides") {
			row = line
		}
	}
	if row == "" {
		t.Fatalf("no Rejected overrides row was rendered:\n%s", buf.String())
	}
	if !strings.HasSuffix(row, rejectedPendingOverridesFile) {
		t.Fatalf("the file name is clipped at 80 columns: %q", row)
	}
	if got := len([]rune(row)); got > 80 {
		t.Fatalf("row is %d columns, the renderer caps at 80: %q", got, row)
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
