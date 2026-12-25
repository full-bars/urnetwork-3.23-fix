package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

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

func testProviderTlsBundle(t *testing.T) (certPem, keyPem []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate TLS key: %v", err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(3600, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create TLS certificate: %v", err)
	}
	keyDer, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal TLS key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer})
}

// A certificate file that exists but does not hold both blocks must not read
// as "no certificate yet", or the client would mint a new one and overwrite it.
func TestProviderTlsReadRefusesPartialFile(t *testing.T) {
	withTempHome(t)

	if cert, key, err := readProviderTlsCertAndKey(); err != nil || cert != nil || key != nil {
		t.Fatalf("missing cert = (%v, %v, %v), want (nil, nil, nil)", cert, key, err)
	}

	certBlock, keyBlock := testProviderTlsBundle(t)
	otherCert, otherKey := testProviderTlsBundle(t)

	writeStateFile(t, ".provider.cert", certBlock)
	if _, _, err := readProviderTlsCertAndKey(); !errors.Is(err, errProviderTlsBundleInvalid) {
		t.Fatalf("cert-only file err = %v, want errProviderTlsBundleInvalid", err)
	}
	writeStateFile(t, ".provider.cert", keyBlock)
	if _, _, err := readProviderTlsCertAndKey(); !errors.Is(err, errProviderTlsBundleInvalid) {
		t.Fatalf("key-only file err = %v, want errProviderTlsBundleInvalid", err)
	}
	writeStateFile(t, ".provider.cert", []byte{})
	if _, _, err := readProviderTlsCertAndKey(); !errors.Is(err, errProviderTlsBundleInvalid) {
		t.Fatalf("empty file err = %v, want errProviderTlsBundleInvalid", err)
	}

	damagedCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("cert")})
	damagedKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("key")})
	writeStateFile(t, ".provider.cert", append(append([]byte{}, damagedCert...), damagedKey...))
	if _, _, err := readProviderTlsCertAndKey(); !errors.Is(err, errProviderTlsBundleInvalid) {
		t.Fatalf("damaged pair err = %v, want errProviderTlsBundleInvalid", err)
	}
	writeStateFile(t, ".provider.cert", append(append([]byte{}, certBlock...), otherKey...))
	if _, _, err := readProviderTlsCertAndKey(); !errors.Is(err, errProviderTlsBundleInvalid) {
		t.Fatalf("mismatched pair err = %v, want errProviderTlsBundleInvalid", err)
	}
	writeStateFile(t, ".provider.cert", append(append([]byte{}, otherCert...), otherKey...))
	writeStateFile(t, ".provider.cert", append(append([]byte{}, certBlock...), keyBlock...))
	cert, key, err := readProviderTlsCertAndKey()
	if err != nil || len(cert) == 0 || len(key) == 0 {
		t.Fatalf("valid cert bundle = (%d, %d, %v), want both blocks", len(cert), len(key), err)
	}
}

// moveAsideInvalidProviderTlsBundle is called after a read saw a bad bundle.
// Another slot may have replaced it with a good bundle in between; under the
// lock the move must re-check and leave a good bundle alone.
func TestMoveAsideInvalidProviderTlsBundleLeavesValidBundle(t *testing.T) {
	withTempHome(t)

	certBlock, keyBlock := testProviderTlsBundle(t)
	certPath := writeStateFile(t, ".provider.cert", append(append([]byte{}, certBlock...), keyBlock...))
	backup, err := moveAsideInvalidProviderTlsBundle()
	if err != nil || backup != "" {
		t.Fatalf("move aside valid bundle = (%q, %v), want no move", backup, err)
	}
	if _, err := os.Stat(certPath); err != nil {
		t.Fatalf("valid bundle disappeared after move check: %v", err)
	}
	matches, err := filepath.Glob(certPath + ".bad.*")
	if err != nil {
		t.Fatalf("glob backup: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("valid bundle was moved aside: %v", matches)
	}
	if err := os.Remove(certPath); err != nil {
		t.Fatalf("remove cert: %v", err)
	}
	if backup, err := moveAsideInvalidProviderTlsBundle(); err != nil || backup != "" {
		t.Fatalf("move aside missing bundle = (%q, %v), want no move", backup, err)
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

// An invalid TLS bundle (missing cert or key, or empty) must be moved aside
// with a timestamped backup name so the slot still starts and regenerates a
// fresh TLS certificate instead of refusing to serve.
func TestLoadProviderIdentityMaterialMovesAsideInvalidTlsBundle(t *testing.T) {
	withTempHome(t)

	certBlock := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("cert")})
	keyBlock := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("key")})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"cert_only", certBlock},
		{"key_only", keyBlock},
		{"empty", []byte{}},
		{"garbage", []byte("not-pem")},
		{"damaged_pair", append(append([]byte{}, certBlock...), keyBlock...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempHome(t)
			certPath := writeStateFile(t, ".provider.cert", tc.data)
			settings := connect.DefaultClientSettings()
			if err := loadProviderIdentityMaterial(settings); err != nil {
				t.Fatalf("invalid TLS bundle refused slot: %v", err)
			}
			if settings.EncryptionSettings != nil && (len(settings.EncryptionSettings.ProvideTlsCertificatePem) != 0 || len(settings.EncryptionSettings.ProvideTlsPrivateKeyPem) != 0) {
				t.Fatalf("invalid TLS bundle populated settings: cert=%d key=%d",
					len(settings.EncryptionSettings.ProvideTlsCertificatePem),
					len(settings.EncryptionSettings.ProvideTlsPrivateKeyPem))
			}
			if _, err := os.Stat(certPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid .provider.cert was not moved aside (stat err = %v)", err)
			}
			matches, err := filepath.Glob(certPath + ".bad.*")
			if err != nil {
				t.Fatalf("glob backup: %v", err)
			}
			if len(matches) != 1 {
				t.Fatalf("backup matches = %v, want 1", matches)
			}
			got, err := os.ReadFile(matches[0])
			if err != nil {
				t.Fatalf("read backup: %v", err)
			}
			if string(got) != string(tc.data) {
				t.Fatalf("backup content = %q, want %q", got, tc.data)
			}
		})
	}
}

// A transient read error (such as EMFILE or EIO) on the stored client key
// must retry with backoff inside the slot and recover without waiting for an
// hourly reload, while an invalid key size fails immediately without retrying.
func TestLoadProviderIdentityMaterialRetriesTransientKeyReadError(t *testing.T) {
	withTempHome(t)

	seed := make([]byte, 32)
	seed[0] = 7
	keyPath := writeStateFile(t, ".provider.key", seed)

	var waits []time.Duration
	prevWait := providerIdentityRetryWait
	providerIdentityRetryWait = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return ctx.Err()
	}
	t.Cleanup(func() { providerIdentityRetryWait = prevWait })

	attempts := 0
	prevRead := providerStateReadFile
	providerStateReadFile = func(name string) ([]byte, error) {
		if name == keyPath {
			attempts++
			if attempts <= 2 {
				return nil, syscall.EIO
			}
		}
		return prevRead(name)
	}
	t.Cleanup(func() { providerStateReadFile = prevRead })

	settings := connect.DefaultClientSettings()
	if err := loadProviderIdentityMaterialContext(context.Background(), settings); err != nil {
		t.Fatalf("transient read error did not recover: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	if len(waits) != 2 {
		t.Fatalf("waits = %v, want 2 backoff waits", waits)
	}
	if string(settings.ClientKeySeed) != string(seed) {
		t.Fatalf("seed = %x, want %x", settings.ClientKeySeed, seed)
	}

	// Context cancellation stops retrying immediately.
	waits = nil
	attempts = 0
	providerStateReadFile = func(name string) ([]byte, error) {
		if name == keyPath {
			attempts++
			return nil, syscall.EMFILE
		}
		return prevRead(name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := loadProviderIdentityMaterialContext(ctx, connect.DefaultClientSettings()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled retry err = %v, want context.Canceled", err)
	}
	if attempts != 1 {
		t.Fatalf("cancelled retry attempts = %d, want 1", attempts)
	}

	// An empty or wrong-size key is permanent and must refuse immediately
	// without retrying or touching the stored file.
	waits = nil
	providerStateReadFile = prevRead
	writeStateFile(t, ".provider.key", []byte("short"))
	if err := loadProviderIdentityMaterialContext(context.Background(), connect.DefaultClientSettings()); !errors.Is(err, errProviderKeyInvalidSize) {
		t.Fatalf("short key err = %v, want errProviderKeyInvalidSize", err)
	}
	if len(waits) != 0 {
		t.Fatalf("short key waited %v, want no retries", waits)
	}
}
