package fleetdevice

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect"
)

// Finding 1: a wallet check change completed while work is being fetched must be
// honoured for that work, including pinning, signing and resending.
func TestSnFleetDeviceRechecksWalletPolicyAfterFetchingWork(t *testing.T) {
	ctx := context.Background()
	keyA := testingFleetPublic(t, testingFleetColdkeySeed)
	keyB := testingFleetPublic(t, testingFleetOtherColdkeySeed)
	hashA, err := HashColdkey(keyA)
	if err != nil {
		t.Fatal(err)
	}
	hashB, err := HashColdkey(keyB)
	if err != nil {
		t.Fatal(err)
	}
	makeWork := func() *snFleetDeviceWork {
		work := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		return work
	}
	assertNoStaleSignature := func(t *testing.T, server *testingFleetServer, signer *testingFleetSigner, store *testingFleetMemoryStore) {
		t.Helper()
		if signer.bindings != 0 {
			t.Fatalf("signed a binding under stale policy: bindings=%d", signer.bindings)
		}
		if store.saved != "" {
			t.Fatalf("saved a pin under stale policy: %s", store.saved)
		}
		for _, sent := range server.signatures {
			if sent.ClientSignature != "" {
				t.Fatalf("sent a signature under stale policy: %+v", sent)
			}
		}
	}

	t.Run("absent check to B during fetch", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		signer := newTestingFleetSigner(t)
		server := &testingFleetServer{store: store, work: makeWork()}
		device := newTestingFleetDevice(t, server, signer, store)
		var current *SaltedColdkeyHash
		device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return current, nil })
		server.onWork = func() { current = hashB }
		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged || !result.ExpectedColdkeyMismatch {
			t.Fatalf("expected a configured-check refusal, got %+v", result)
		}
		assertNoStaleSignature(t, server, signer, store)
	})

	t.Run("check A to B during fetch", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		signer := newTestingFleetSigner(t)
		server := &testingFleetServer{store: store, work: makeWork()}
		device := newTestingFleetDevice(t, server, signer, store)
		current := hashA
		device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return current, nil })
		server.onWork = func() { current = hashB }
		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged || !result.ExpectedColdkeyMismatch {
			t.Fatalf("expected a configured-check refusal, got %+v", result)
		}
		assertNoStaleSignature(t, server, signer, store)
	})

	t.Run("readable check to unreadable during fetch", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		signer := newTestingFleetSigner(t)
		server := &testingFleetServer{store: store, work: makeWork()}
		device := newTestingFleetDevice(t, server, signer, store)
		current := hashA
		var currentErr error
		device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return current, currentErr })
		server.onWork = func() { current = nil; currentErr = errors.New("corrupt file") }
		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalStateUnreadable {
			t.Fatalf("expected an unreadable-check refusal, got %+v", result)
		}
		assertNoStaleSignature(t, server, signer, store)
	})

	t.Run("policy change during fetch blocks resend", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		signer := newTestingFleetSigner(t)
		work := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		server := &testingFleetServer{store: store, work: work}
		device := newTestingFleetDevice(t, server, signer, store)
		current := hashA
		device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return current, nil })
		if result, err := device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionSigned {
			t.Fatalf("setup sign failed: %+v %v", result, err)
		}
		before := len(server.signatures)
		server.work = testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		server.onWork = func() { current = hashB }
		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged {
			t.Fatalf("expected a configured-check refusal for the resend, got %+v", result)
		}
		if len(server.signatures) > before && server.signatures[len(server.signatures)-1].ClientSignature != "" {
			t.Fatalf("resent a signature under stale policy: %+v", server.signatures[len(server.signatures)-1])
		}
	})

	t.Run("hot restart off blocks resend", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		signer := newTestingFleetSigner(t)
		work := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		server := &testingFleetServer{store: store, work: work}
		device := newTestingFleetDevice(t, server, signer, store)
		if result, err := device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionSigned {
			t.Fatalf("setup sign failed: %+v %v", result, err)
		}
		before := len(server.signatures)
		device.SetCanSign(func() error { return errors.New("hot restart is off") })
		server.work = testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		if _, err := device.CheckSync(ctx); err == nil || !strings.Contains(err.Error(), "hot restart") {
			t.Fatalf("expected a hot restart error on resend, got %v", err)
		}
		if len(server.signatures) != before {
			t.Fatalf("resent a signature while hot restart was off: %+v", server.signatures)
		}
	})
}

// Finding 2: one payout wallet per network across every slot, including already
// pinned slots, every sibling pin, and unreadable sibling state.
func TestSnFleetDevicePinnedDeviceValidatesSiblingPins(t *testing.T) {
	ctx := context.Background()
	keyA := testingFleetPublic(t, testingFleetColdkeySeed)
	keyB := testingFleetPublic(t, testingFleetOtherColdkeySeed)
	hashA, err := HashColdkey(keyA)
	if err != nil {
		t.Fatal(err)
	}
	hashB, err := HashColdkey(keyB)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("pinned device refuses a different sibling pin", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		server := &testingFleetServer{store: store, work: &snFleetDeviceWork{
			NextCheckSeconds: 3600,
			Consent:          testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1),
		}}
		signer := newTestingFleetSigner(t)
		device := newTestingFleetDevice(t, server, signer, store)
		if result, err := device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionPinned {
			t.Fatalf("setup pin failed: %+v %v", result, err)
		}
		device.SetSiblingColdkeyPin(nil, func(networkId connect.Id) ([]*SaltedColdkeyHash, error) {
			return []*SaltedColdkeyHash{hashB}, nil
		})
		server.work = testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged || result.ExpectedColdkeyMismatch {
			t.Fatalf("expected sibling pin refusal, got %+v", result)
		}
		if signer.bindings != 0 {
			t.Fatalf("signed despite sibling mismatch: bindings=%d", signer.bindings)
		}
	})

	t.Run("pinned device refuses unreadable sibling state", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		server := &testingFleetServer{store: store, work: &snFleetDeviceWork{
			NextCheckSeconds: 3600,
			Consent:          testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1),
		}}
		signer := newTestingFleetSigner(t)
		device := newTestingFleetDevice(t, server, signer, store)
		if result, err := device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionPinned {
			t.Fatalf("setup pin failed: %+v %v", result, err)
		}
		device.SetSiblingColdkeyPin(nil, func(networkId connect.Id) ([]*SaltedColdkeyHash, error) {
			return nil, errors.New("sibling state unreadable")
		})
		server.work = testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalStateUnreadable {
			t.Fatalf("expected unreadable sibling refusal, got %+v", result)
		}
		if signer.bindings != 0 {
			t.Fatalf("signed despite unreadable sibling state: bindings=%d", signer.bindings)
		}
	})

	t.Run("every sibling pin is compared through Match", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		server := &testingFleetServer{store: store, work: &snFleetDeviceWork{
			NextCheckSeconds: 3600,
			Consent:          testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1),
		}}
		device := newTestingFleetDevice(t, server, newTestingFleetSigner(t), store)
		device.SetSiblingColdkeyPin(nil, func(networkId connect.Id) ([]*SaltedColdkeyHash, error) {
			return []*SaltedColdkeyHash{hashA, hashB}, nil
		})
		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged {
			t.Fatalf("expected refusal against the differing sibling pin, got %+v", result)
		}
		if store.saved != "" {
			t.Fatalf("pinned while sibling pins conflict: %s", store.saved)
		}
	})
}

// Finding 3: leave and reset preserve unknown or unreadable state instead of
// replacing it with fresh history.
func TestSnFleetDeviceLeaveAndResetPreserveUnreadableState(t *testing.T) {
	ctx := context.Background()
	const newer = `{"schema":"urnetwork-fleet-device-state-v2","signed":{"1":{}}}`
	for _, tc := range []struct {
		name  string
		saved string
		read  string
	}{
		{name: "newer schema with changed field type", saved: newer},
		{name: "read failure", read: "not-json"},
	} {
		t.Run(tc.name+"/leave", func(t *testing.T) {
			store := &testingFleetMemoryStore{saved: tc.saved, unreadable: tc.read}
			server := &testingFleetServer{store: store, binding: &snFleetDeviceBinding{Bound: false}}
			device := newTestingFleetDevice(t, server, newTestingFleetSigner(t), store)
			if _, err := device.LeaveSync(ctx); err == nil {
				t.Fatal("expected leave to fail on unreadable state")
			}
			if store.saved != tc.saved || store.saves != 0 {
				t.Fatalf("leave changed saved state: saves=%d saved=%q", store.saves, store.saved)
			}
		})
		t.Run(tc.name+"/reset", func(t *testing.T) {
			store := &testingFleetMemoryStore{saved: tc.saved, unreadable: tc.read}
			server := &testingFleetServer{store: store}
			device := newTestingFleetDevice(t, server, newTestingFleetSigner(t), store)
			if err := device.Reset(); err == nil {
				t.Fatal("expected reset to fail on unreadable state")
			}
			if store.saved != tc.saved || store.saves != 0 {
				t.Fatalf("reset changed saved state: saves=%d saved=%q", store.saves, store.saved)
			}
		})
	}
}

// Finding 5: redaction catches addresses adjacent to underscores and letters,
// and untrusted leave errors are fixed local text.
func TestRedactColdkeyTextAdjacentCharactersAndLeaveError(t *testing.T) {
	key := testingFleetPublic(t, testingFleetColdkeySeed)
	addr, err := ss58.Encode(key, 42)
	if err != nil {
		t.Fatal(err)
	}
	hexKey := snFleetHex(key[:])
	for _, text := range []string{
		"_" + hexKey + "_",
		"x" + hexKey + "y",
		"_" + addr + "_",
		"x" + addr + "y",
		"name" + addr + "tail",
	} {
		out := RedactColdkeyText("server rejected " + text + " end")
		if strings.Contains(out, addr) || strings.Contains(out, hexKey) {
			t.Fatalf("RedactColdkeyText leaked %q in %q", text, out)
		}
		logOut := RedactWalletLogText("server rejected "+text+" end", false)
		if strings.Contains(logOut, addr) || strings.Contains(logOut, hexKey) {
			t.Fatalf("RedactWalletLogText leaked %q in %q", text, logOut)
		}
	}
	out := RedactWalletLogText("hotkey "+strings.Repeat("ab", 32)+" wallet _"+addr+"_", true)
	if strings.Contains(out, addr) {
		t.Fatalf("public-hex log mode leaked an adjacent SS58 address: %q", out)
	}

	store := &testingFleetMemoryStore{}
	server := &testingFleetServer{
		store:   store,
		binding: &snFleetDeviceBinding{Bound: false},
		leave: func(*snFleetDeviceLeaveArgs) *snFleetDeviceLeaveResult {
			return &snFleetDeviceLeaveResult{Error: &SnError{Message: "relay failed for _" + addr + "_ and _" + hexKey + "_"}}
		},
	}
	device := newTestingFleetDevice(t, server, newTestingFleetSigner(t), store)
	_, err = device.LeaveSync(context.Background())
	if err == nil {
		t.Fatal("expected leave error")
	}
	if strings.Contains(err.Error(), addr) || strings.Contains(err.Error(), hexKey) {
		t.Fatalf("leave error leaked wallet text: %v", err)
	}
	if strings.Contains(err.Error(), "relay failed") {
		t.Fatalf("leave error echoed untrusted server text: %v", err)
	}
}

// Finding 2 (blocking): a wallet check change that completes under the same
// lock the wallet writer takes must gate the pin, signature and resend commits
// that run under it, including a change made while waiting for the lock.
func TestSnFleetDeviceWalletChangeUnderCommitLock(t *testing.T) {
	ctx := context.Background()
	keyA := testingFleetPublic(t, testingFleetColdkeySeed)
	keyB := testingFleetPublic(t, testingFleetOtherColdkeySeed)
	hashA, err := HashColdkey(keyA)
	if err != nil {
		t.Fatal(err)
	}
	hashA2, err := HashColdkey(keyA)
	if err != nil {
		t.Fatal(err)
	}
	hashB, err := HashColdkey(keyB)
	if err != nil {
		t.Fatal(err)
	}
	// two separately salted pins of the same wallet A
	siblingPins := []*SaltedColdkeyHash{hashA, hashA2}
	pinnedWork := func() *snFleetDeviceWork {
		work := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		return work
	}
	bindingWork := func() *snFleetDeviceWork {
		return testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
	}
	type fixture struct {
		device  *SnFleetDevice
		server  *testingFleetServer
		signer  *testingFleetSigner
		store   *testingFleetMemoryStore
		current *atomic.Pointer[SaltedColdkeyHash]
		broken  *atomic.Bool
	}
	newFixture := func(t *testing.T, work *snFleetDeviceWork) *fixture {
		t.Helper()
		f := &fixture{
			server:  &testingFleetServer{work: work},
			signer:  newTestingFleetSigner(t),
			store:   &testingFleetMemoryStore{},
			current: &atomic.Pointer[SaltedColdkeyHash]{},
			broken:  &atomic.Bool{},
		}
		f.server.store = f.store
		f.current.Store(hashA)
		f.device = newTestingFleetDevice(t, f.server, f.signer, f.store)
		f.device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) {
			if f.broken.Load() {
				return nil, errors.New("corrupt file")
			}
			return f.current.Load(), nil
		})
		f.device.SetSiblingColdkeyPin(&sync.Mutex{}, func(connect.Id) ([]*SaltedColdkeyHash, error) {
			return siblingPins, nil
		})
		return f
	}
	signedSent := func(server *testingFleetServer) int {
		server.lock.Lock()
		defer server.lock.Unlock()
		n := 0
		for _, sent := range server.signatures {
			if sent.ClientSignature != "" {
				n++
			}
		}
		return n
	}
	assertNoSigning := func(t *testing.T, f *fixture) {
		t.Helper()
		if f.signer.bindings != 0 {
			t.Fatalf("signed a binding under stale policy: bindings=%d", f.signer.bindings)
		}
		if f.store.saved != "" {
			t.Fatalf("saved a pin under stale policy: %s", f.store.saved)
		}
		if n := signedSent(f.server); n != 0 {
			t.Fatalf("sent %d signature(s) under stale policy", n)
		}
	}

	t.Run("switch at commit entry refuses fresh consent and binding", func(t *testing.T) {
		f := newFixture(t, pinnedWork())
		f.device.SetSiblingPinCommitLock(func(fn func() error) error {
			f.current.Store(hashB)
			return fn()
		})
		result, err := f.device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged || !result.ExpectedColdkeyMismatch {
			t.Fatalf("expected configured-check refusal, got %+v", result)
		}
		assertNoSigning(t, f)
	})

	t.Run("switch at commit entry refuses resend", func(t *testing.T) {
		f := newFixture(t, pinnedWork())
		f.device.SetSiblingPinCommitLock(func(fn func() error) error { return fn() })
		if result, err := f.device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionSigned {
			t.Fatalf("setup sign failed: %+v %v", result, err)
		}
		if f.signer.bindings != 1 || signedSent(f.server) != 1 {
			t.Fatalf("setup: bindings=%d sent=%d", f.signer.bindings, signedSent(f.server))
		}
		f.server.lock.Lock()
		f.server.work = bindingWork()
		f.server.lock.Unlock()
		f.device.SetSiblingPinCommitLock(func(fn func() error) error {
			f.current.Store(hashB)
			return fn()
		})
		result, err := f.device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged || !result.ExpectedColdkeyMismatch {
			t.Fatalf("expected configured-check refusal for the resend, got %+v", result)
		}
		if f.signer.bindings != 1 || signedSent(f.server) != 1 {
			t.Fatalf("resent under stale policy: bindings=%d sent=%d", f.signer.bindings, signedSent(f.server))
		}
	})

	t.Run("unchanged check still signs then resends with one signing operation", func(t *testing.T) {
		f := newFixture(t, pinnedWork())
		f.device.SetSiblingPinCommitLock(func(fn func() error) error { return fn() })
		first, err := f.device.CheckSync(ctx)
		if err != nil || first.Action != SnFleetDeviceActionSigned {
			t.Fatalf("first check failed: %+v %v", first, err)
		}
		f.server.lock.Lock()
		f.server.work = bindingWork()
		f.server.lock.Unlock()
		second, err := f.device.CheckSync(ctx)
		if err != nil || second.Action != SnFleetDeviceActionResent {
			t.Fatalf("second check failed: %+v %v", second, err)
		}
		if f.signer.bindings != 1 {
			t.Fatalf("signed %d times, want one signing operation", f.signer.bindings)
		}
		if n := signedSent(f.server); n != 2 {
			t.Fatalf("sent %d signed submissions, want the sign and one resend", n)
		}
	})

	t.Run("change during lock wait is seen before the decision", func(t *testing.T) {
		f := newFixture(t, pinnedWork())
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		f.device.SetSiblingPinCommitLock(func(fn func() error) error {
			once.Do(func() { close(entered) })
			<-release
			return fn()
		})
		type outcome struct {
			result *SnFleetDeviceCheckResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := f.device.CheckSync(ctx)
			done <- outcome{result, err}
		}()
		<-entered
		f.current.Store(hashB)
		close(release)
		got := <-done
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.result.Action != SnFleetDeviceActionRefused || got.result.RefusalCode != SnFleetRefusalColdkeyChanged || !got.result.ExpectedColdkeyMismatch {
			t.Fatalf("expected configured-check refusal, got %+v", got.result)
		}
		assertNoSigning(t, f)
	})

	t.Run("unreadable check under commit lock stops signing", func(t *testing.T) {
		f := newFixture(t, pinnedWork())
		f.device.SetSiblingPinCommitLock(func(fn func() error) error {
			f.broken.Store(true)
			return fn()
		})
		result, err := f.device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalStateUnreadable {
			t.Fatalf("expected unreadable-check refusal, got %+v", result)
		}
		assertNoSigning(t, f)
	})
}
