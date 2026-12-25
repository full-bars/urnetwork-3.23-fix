package main

import (
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/urnetwork/connect"
)

func writeStateFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p, err := providerStatePath(name)
	if err != nil {
		t.Fatalf("providerStatePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

// A missing key file is a fresh install. An empty or short one is not: the
// client would mint a new key and the provider would write it over the stored
// one, losing the identity for good.
func TestProviderKeyReadRefusesEmptyAndShortFile(t *testing.T) {
	withTempHome(t)

	if seed, err := readProviderClientKeySeed(); err != nil || seed != nil {
		t.Fatalf("missing key = (%v, %v), want (nil, nil)", seed, err)
	}

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", []byte{}},
		{"short", []byte("too-short")},
		{"long", make([]byte, 33)},
	} {
		writeStateFile(t, ".provider.key", tc.data)
		if seed, err := readProviderClientKeySeed(); err == nil {
			t.Fatalf("%s key file read as %d bytes with no error, want a refusal", tc.name, len(seed))
		}
	}

	seed := make([]byte, 32)
	seed[0] = 9
	writeStateFile(t, ".provider.key", seed)
	got, err := readProviderClientKeySeed()
	if err != nil || string(got) != string(seed) {
		t.Fatalf("valid key read = (%x, %v), want the stored seed", got, err)
	}
}

// The key is written again on every proxy launch. Rewriting an identical file
// is another chance for a power cut to land mid-write, so an unchanged key
// must not be written at all.
func TestProviderKeyWriteSkipsUnchanged(t *testing.T) {
	withTempHome(t)

	renames := 0
	prev := atomicFileRename
	atomicFileRename = func(from, to string) error {
		renames++
		return prev(from, to)
	}
	t.Cleanup(func() { atomicFileRename = prev })

	seed := make([]byte, 32)
	seed[0] = 3
	if err := writeProviderClientKeySeed(seed); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if renames != 1 {
		t.Fatalf("first write renamed %d times, want 1", renames)
	}
	if err := writeProviderClientKeySeed(seed); err != nil {
		t.Fatalf("second write: %v", err)
	}
	if renames != 1 {
		t.Fatalf("an unchanged key was rewritten (%d renames), want 1", renames)
	}
	seed[0] = 4
	if err := writeProviderClientKeySeed(seed); err != nil {
		t.Fatalf("changed write: %v", err)
	}
	if renames != 2 {
		t.Fatalf("a changed key was not written (%d renames), want 2", renames)
	}
}

// The key, the TLS certificate and the login all go through atomicWriteFile.
// Without an fsync before the rename a power cut can leave the renamed file
// empty on some filesystems.
func TestAtomicWriteFileSyncsBeforeRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.file")

	var order []string
	prevSync, prevRename := atomicFileSync, atomicFileRename
	atomicFileSync = func(f *os.File) error {
		order = append(order, "sync")
		return f.Sync()
	}
	atomicFileRename = func(from, to string) error {
		order = append(order, "rename")
		return prevRename(from, to)
	}
	t.Cleanup(func() { atomicFileSync, atomicFileRename = prevSync, prevRename })

	if err := atomicWriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatalf("atomicWriteFile: %v", err)
	}
	if len(order) != 2 || order[0] != "sync" || order[1] != "rename" {
		t.Fatalf("write order = %v, want [sync rename]", order)
	}

	// A failed fsync must leave the target untouched and no temp file behind.
	atomicFileSync = func(*os.File) error { return errors.New("injected fsync failure") }
	if err := atomicWriteFile(path, []byte("new"), 0o600); err == nil {
		t.Fatal("atomicWriteFile succeeded with a failing fsync")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "data" {
		t.Fatalf("target after a failed fsync = (%q, %v), want the previous bytes", got, err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "state.file" {
			t.Fatalf("leftover file after a failed write: %s", e.Name())
		}
	}
}

// A certificate file that exists but does not hold both blocks must not read
// as "no certificate yet", or the client would mint a new one and overwrite it.
func TestProviderTlsReadRefusesPartialFile(t *testing.T) {
	withTempHome(t)

	if cert, key, err := readProviderTlsCertAndKey(); err != nil || cert != nil || key != nil {
		t.Fatalf("missing cert = (%v, %v, %v), want (nil, nil, nil)", cert, key, err)
	}

	certBlock := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("cert")})
	keyBlock := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("key")})

	writeStateFile(t, ".provider.cert", certBlock)
	if _, _, err := readProviderTlsCertAndKey(); err == nil {
		t.Fatal("a cert-only file read as usable, want a refusal")
	}
	writeStateFile(t, ".provider.cert", keyBlock)
	if _, _, err := readProviderTlsCertAndKey(); err == nil {
		t.Fatal("a key-only file read as usable, want a refusal")
	}
	writeStateFile(t, ".provider.cert", []byte{})
	if _, _, err := readProviderTlsCertAndKey(); err == nil {
		t.Fatal("an empty cert file read as usable, want a refusal")
	}

	writeStateFile(t, ".provider.cert", append(append([]byte{}, certBlock...), keyBlock...))
	cert, key, err := readProviderTlsCertAndKey()
	if err != nil || len(cert) == 0 || len(key) == 0 {
		t.Fatalf("valid cert bundle = (%d, %d, %v), want both blocks", len(cert), len(key), err)
	}
}

// The slot refuses to start when the stored identity cannot be read, so the
// client never mints a replacement key over the file.
func TestLoadProviderIdentityMaterialRefusesUnusableKey(t *testing.T) {
	withTempHome(t)

	settings := connect.DefaultClientSettings()
	if err := loadProviderIdentityMaterial(settings); err != nil {
		t.Fatalf("fresh install refused: %v", err)
	}
	if len(settings.ClientKeySeed) != 0 {
		t.Fatalf("fresh install set a seed of %d bytes", len(settings.ClientKeySeed))
	}

	writeStateFile(t, ".provider.key", []byte{})
	if err := loadProviderIdentityMaterial(connect.DefaultClientSettings()); err == nil {
		t.Fatal("an empty key file was accepted, want a refusal")
	}
	writeStateFile(t, ".provider.key", []byte("short"))
	if err := loadProviderIdentityMaterial(connect.DefaultClientSettings()); err == nil {
		t.Fatal("a short key file was accepted, want a refusal")
	}

	seed := make([]byte, 32)
	seed[0] = 5
	writeStateFile(t, ".provider.key", seed)
	settings = connect.DefaultClientSettings()
	if err := loadProviderIdentityMaterial(settings); err != nil {
		t.Fatalf("valid key refused: %v", err)
	}
	if string(settings.ClientKeySeed) != string(seed) {
		t.Fatalf("seed = %x, want %x", settings.ClientKeySeed, seed)
	}
}
