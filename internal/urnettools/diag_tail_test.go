package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func diagTailTestFile(t *testing.T, body string, n int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	text, err := diagTailLogFile(f, n)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// TestDiagTailLogFileReadsOnlyTheEnd: a large log costs a fixed read, and the
// text says so when that was not enough for all the lines.
func TestDiagTailLogFileReadsOnlyTheEnd(t *testing.T) {
	prev := diagTailBudget
	diagTailBudget = 100
	t.Cleanup(func() { diagTailBudget = prev })

	var body strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&body, "line-%04d\n", i) // 10 bytes each
	}
	// 100 bytes hold ten lines. Whether the first of them is whole is not
	// known, so nine are certain.
	got := diagTailTestFile(t, body.String(), 50)
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) < 10 || !strings.Contains(lines[0], "older lines were left out") || lines[len(lines)-1] != "line-0099" {
		t.Fatalf("tail past the budget = %q", got)
	}
	for _, line := range lines[1:] {
		if len(line) != len("line-0000") {
			t.Errorf("partial line %q was kept", line)
		}
	}
	if strings.Contains(got, "line-0089") {
		t.Errorf("read past the budget: %q", got)
	}

	// Enough lines inside the budget: no note.
	if got := diagTailTestFile(t, body.String(), 3); got != "line-0097\nline-0098\nline-0099\n" {
		t.Errorf("tail inside the budget = %q", got)
	}
	// A file smaller than the budget is read whole.
	if got := diagTailTestFile(t, "a\nb\n", 50); got != "a\nb\n" {
		t.Errorf("small file = %q", got)
	}
	// The start of a cut line is unknown, so none of it is kept.
	got = diagTailTestFile(t, "token="+strings.Repeat("x", 500), 50)
	if strings.Contains(got, "xx") || !strings.Contains(got, "older lines were left out") {
		t.Errorf("one line longer than the budget = %q", got)
	}
}

func TestDiagTailLinesKeepsOrderPastTheLimit(t *testing.T) {
	got, err := diagTailLines(strings.NewReader("a\nb\n\nc\nd\ne\n"), 3)
	if err != nil || got != "c\nd\ne\n" {
		t.Fatalf("tail = %q, %v", got, err)
	}
}
