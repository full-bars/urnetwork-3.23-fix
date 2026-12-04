package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReviewCleanupGlobMetacharacterDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state[1]")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, ".client-identities-secret")
	if err := os.WriteFile(p, []byte("client digest"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := removeClientIdentityStore(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("sensitive temp file remains: %v", err)
	}
}

func TestCleanupReportsDirectoryReadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := removeClientIdentityStore(path); err == nil {
		t.Fatal("expected directory enumeration error")
	}
}
