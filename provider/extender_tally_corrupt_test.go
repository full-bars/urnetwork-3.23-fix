package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtenderTallyCorruptPreserved(t *testing.T) {
	for _, kind := range []string{"requests", "bytes", "bytes-recover"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tally.json")
			load := func() error {
				if kind == "requests" {
					return newExtenderTally(path).Load()
				}
				tally := newExtenderBytesTally(path)
				if kind == "bytes-recover" {
					return tally.recoverUnread()
				}
				return tally.Load()
			}
			for _, data := range []string{"first broken", "second broken"} {
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				_ = load()
				got, err := os.ReadFile(path + ".corrupt")
				if err != nil || string(got) != data {
					t.Fatalf("preserved %q: %v", got, err)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("original remains: %v", err)
				}
			}
			if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := load(); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != `{}` {
				t.Fatalf("good file changed: %q %v", data, err)
			}
		})
	}
}

func TestExtenderTallyCorruptLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	var log string
	preserveCorruptTally(path, fmt.Errorf("bad json"), func(format string, args ...any) { log += fmt.Sprintf(format, args...) })
	if !strings.Contains(log, path) || !strings.Contains(log, "bad json") {
		t.Fatalf("log: %q", log)
	}
}
