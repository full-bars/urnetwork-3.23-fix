package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"io"
	"path/filepath"
	"testing"
	"time"
)

const testVouchNetworkHost = "example.com"

func signTestVouchRecord(
	t *testing.T,
	rootPrivateKey ed25519.PrivateKey,
	publicKey ed25519.PublicKey,
	ip string,
	issueTime time.Time,
) *protocol.ExtenderRecord {
	t.Helper()
	record, err := connect.SignExtenderRecord(rootPrivateKey, &protocol.ExtenderRecordBody{
		PublicKey: publicKey,
		Addresses: []*protocol.ExtenderAddress{
			{Ip: ip, IpVersion: 4, Carriers: []string{connect.ExtenderCarrierTcp}},
		},
		TcpPort:      443,
		CountryCode:  "zz",
		IssueTimeMs:  uint64(issueTime.UnixMilli()),
		ExpireTimeMs: uint64(issueTime.Add(24 * time.Hour).UnixMilli()),
		NetworkHost:  testVouchNetworkHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestExtenderRoleProbeDirectoryLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &extenderRole{ctx: ctx, cancel: cancel, ready: make(chan struct{}), config: defaultExtenderRoleConfig()}
	verify := r.verifyProbePeer
	root, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if verify(root) {
		t.Fatal("admitted before attachment")
	}
	settings := connect.DefaultExtenderDirectorySettings()
	settings.NetworkHosts = []string{testVouchNetworkHost}
	settings.MaxActiveRecordCount = 1
	directory := connect.NewExtenderDirectory(ctx, settings)
	defer directory.Close()
	directory.SetRootKeys(connect.NewExtenderRootKeySet(root))
	r.setDiscoveryDirectory(directory, testVouchNetworkHost)
	for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		peer, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := directory.ApplyRecord(signTestVouchRecord(t, private, peer, ip, time.Now()), connect.ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		if !verify(peer) {
			t.Fatal("refused verified peer")
		}
	}
	if directory.VouchedKeyCount() != 1 {
		t.Fatal("no evicted peer")
	}
	r.shutdown()
	if directory.VouchedKeyCount() != 0 {
		t.Fatal("gate leaked on shutdown")
	}
}

func TestExtenderDirectoryStreamKeepsPreviousSnapshotOnError(t *testing.T) {
	store := extenderDirectoryFileStore{path: filepath.Join(t.TempDir(), "directory")}
	if err := store.SaveStream(func(w io.Writer) error { _, err := io.WriteString(w, "saved"); return err }); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("interrupted")
	if err := store.SaveStream(func(w io.Writer) error { _, _ = io.WriteString(w, "partial"); return failed }); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	if b, err := store.Load(); err != nil || string(b) != "saved" {
		t.Fatalf("snapshot %q, %v", b, err)
	}
}
