package urnettools

import "testing"

// The clipboard that urtop builds for itself must not start a tool in a test.
func TestTopClipboardIsStubbedInTests(t *testing.T) {
	if err := newTopClipboard(nil).run("clip.exe", nil, "test"); err == nil {
		t.Fatal("a test reached the real clipboard")
	}
}
