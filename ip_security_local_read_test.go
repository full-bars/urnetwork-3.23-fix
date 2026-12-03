package connect

// Reading the host's addresses (ip_security_local.go): a read that lost a
// live interface is not a success, and a guard that joins while the first
// read is running waits for it.

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func testInterfaceAddress(t *testing.T, value string) net.Addr {
	t.Helper()
	ip, subnet, err := net.ParseCIDR(value)
	if err != nil {
		t.Error(err)
		return nil
	}
	subnet.IP = ip
	return subnet
}

func TestProviderLocalPerInterfaceReadFailure(t *testing.T) {
	kept := net.Interface{Index: 1, Name: "kept0"}
	failing := net.Interface{Index: 2, Name: "failing0"}
	addresses := func(iface *net.Interface) ([]net.Addr, error) {
		if iface.Index == failing.Index {
			return nil, errors.New("read refused")
		}
		return []net.Addr{testInterfaceAddress(t, "198.51.100.20/32")}, nil
	}

	// still listed: the read is incomplete, so it fails
	stillThere := func() ([]net.Interface, error) {
		return []net.Interface{kept, failing}, nil
	}
	if got, err := providerLocalAddressesByInterface(stillThere, addresses); err == nil {
		t.Errorf("a live interface that cannot be read returned %v with no error", got)
	}

	// gone on the second look: it vanished, so the rest is the whole host
	var lists atomic.Int64
	vanished := func() ([]net.Interface, error) {
		if lists.Add(1) == 1 {
			return []net.Interface{kept, failing}, nil
		}
		return []net.Interface{kept}, nil
	}
	got, err := providerLocalAddressesByInterface(vanished, addresses)
	if err != nil || len(got) != 1 {
		t.Errorf("vanished interface: addresses %v err %v, want 1 address", got, err)
	}

	var changedLists atomic.Int64
	added := net.Interface{Index: 3, Name: "added0"}
	changed := func() ([]net.Interface, error) {
		if changedLists.Add(1) == 1 {
			return []net.Interface{kept, failing}, nil
		}
		return []net.Interface{kept, added}, nil
	}
	if got, err := providerLocalAddressesByInterface(changed, addresses); err == nil {
		t.Errorf("new unread interface returned %v with no error", got)
	}
}

func TestProviderLocalSecondGuardWaitsForTheFirstRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var reads atomic.Int64
	started := make(chan struct{})
	unblock := make(chan struct{})
	older := testInterfaceAddress(t, "198.51.100.20/32")
	newer := testInterfaceAddress(t, "198.51.100.99/32")
	read := func() ([]net.Addr, error) {
		switch reads.Add(1) {
		case 1:
			return []net.Addr{older}, nil
		case 2:
			close(started)
			<-unblock
		}
		return []net.Addr{newer}, nil
	}
	settings := defaultProviderLocalNetworksSettings()
	settings.RefreshInterval = 0
	networks := newProviderLocalNetworks(ctx, settings, read, time.After)

	// leave an older snapshot behind, then go idle
	networks.acquire()()

	first := make(chan func(), 1)
	go func() { first <- networks.acquire() }()
	<-started

	second := make(chan func(), 1)
	go func() { second <- networks.acquire() }()
	deadline := time.After(5 * time.Second)
	for {
		networks.stateLock.Lock()
		joined := networks.guardCount == 2
		networks.stateLock.Unlock()
		if joined {
			break
		}
		select {
		case <-deadline:
			close(unblock)
			t.Fatal("second guard did not join")
		default:
			runtime.Gosched()
		}
	}
	early := false
	var releaseSecond func()
	select {
	case releaseSecond = <-second:
		early = true
		t.Error("the second guard returned before the first read finished")
	case <-time.After(200 * time.Millisecond):
	}

	close(unblock)
	releaseFirst := <-first
	defer releaseFirst()
	if !early {
		releaseSecond = <-second
	}
	defer releaseSecond()
	if !networks.containsAddr(netip.MustParseAddr("198.51.100.99")) {
		t.Error("the new address is not in the snapshot")
	}
}

// A network change that arrives while a guard is live starts the change delay,
// and the last guard can release during it. The loop then has nobody to read
// for: the next guard reads before it returns, so a read here would only make
// that guard wait for a second one.
func TestProviderLocalSkipsTheReadAfterTheLastGuardReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		var reads atomic.Int64
		read := func() ([]net.Addr, error) {
			reads.Add(1)
			return []net.Addr{testInterfaceAddress(t, "198.51.100.20/32")}, nil
		}
		settings := defaultProviderLocalNetworksSettings()
		settings.RefreshInterval = 0
		settings.NetworkChangeDelay = time.Second
		networks := newProviderLocalNetworks(ctx, settings, read, time.After)
		synctest.Wait()

		release := networks.acquire()
		synctest.Wait()
		if got := reads.Load(); got != 1 {
			t.Fatalf("reads after acquire = %d, want 1", got)
		}

		networks.networkChanged()
		synctest.Wait()
		release()
		synctest.Wait()

		// Past the change delay: without the guard check the loop reads here.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := reads.Load(); got != 1 {
			t.Fatalf("reads after the last guard released = %d, want 1", got)
		}

		// The next guard still starts from a current snapshot.
		releaseAgain := networks.acquire()
		synctest.Wait()
		if got := reads.Load(); got != 2 {
			t.Fatalf("reads after a new guard = %d, want 2", got)
		}
		releaseAgain()
	})
}
