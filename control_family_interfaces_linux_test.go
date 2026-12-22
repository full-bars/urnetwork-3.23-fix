//go:build linux && !android

package connect

// The interface table as linux answers it (hostControlFamilyInterfaces): the
// same table net gives, read with one dump of the addresses. Read from this
// host's own table; nothing leaves the machine and a failure prints no
// address.

import (
	"math"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"
)

// The bytes one call of f allocates, the least of five calls. Read in a process
// of the test's own (allocationsInFreshProcess).
func hostInterfaceTableAllocatedByteCount(f func() error) (int64, error) {
	least := int64(math.MaxInt64)
	var before runtime.MemStats
	var after runtime.MemStats
	for range 5 {
		runtime.ReadMemStats(&before)
		if err := f(); err != nil {
			return 0, err
		}
		runtime.ReadMemStats(&after)
		least = min(least, int64(after.TotalAlloc-before.TotalAlloc))
	}
	return least, nil
}

type hostInterfaceTableEntry struct {
	name  string
	flags net.Flags
	addrs []string
}

func snapshotHostInterfaceTable() ([]hostInterfaceTableEntry, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	entries := make([]hostInterfaceTableEntry, len(interfaces))
	for i, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		entry := hostInterfaceTableEntry{
			name:  iface.Name,
			flags: iface.Flags,
			addrs: make([]string, 0, len(addrs)),
		}
		for _, addr := range addrs {
			entry.addrs = append(entry.addrs, addr.String())
		}
		entries[i] = entry
	}
	return entries, nil
}

func hostInterfaceTablesEqual(a, b []hostInterfaceTableEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].name != b[i].name || a[i].flags != b[i].flags || !slices.Equal(a[i].addrs, b[i].addrs) {
			return false
		}
	}
	return true
}

// Reading the table costs the interface dump and one address dump, whatever
// the number of interfaces. Until 2026-12-18 each interface was asked for its
// own addresses, and linux answers that with a dump of every interface's: on
// a host with an interface per proxy the read was quadratic, and the two reads
// of a device's construction were up to a tenth of all it allocated.
func TestHostInterfaceTableReadsTheAddressesOnce(t *testing.T) {
	if os.Getenv("UR_ALLOC_FRESH_PROCESS") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), "UR_ALLOC_FRESH_PROCESS=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fresh process failed: %v\n%s", err, out)
		}
		return
	}
	var tableByteCount, interfacesByteCount, addrsByteCount int64
	interfaceCount := 0
	stable := false
	for attempt := 0; attempt < 5 && !stable; attempt++ {
		before, err := snapshotHostInterfaceTable()
		if err != nil {
			t.Skipf("this host's interface table cannot be read: %v", err)
		}
		if len(before) < 4 {
			// with so few interfaces a dump each is no more than twice one dump
			t.Skipf("this host has %d interfaces, the cost of a dump per interface needs 4", len(before))
		}
		tableByteCount, err = hostInterfaceTableAllocatedByteCount(func() error {
			_, err := hostControlFamilyInterfaces()
			return err
		})
		if err != nil {
			t.Fatalf("host interface table read failed: %v", err)
		}
		interfacesByteCount, err = hostInterfaceTableAllocatedByteCount(func() error {
			_, err := net.Interfaces()
			return err
		})
		if err != nil {
			t.Fatalf("interface enumeration failed: %v", err)
		}
		addrsByteCount, err = hostInterfaceTableAllocatedByteCount(func() error {
			_, err := net.InterfaceAddrs()
			return err
		})
		if err != nil {
			t.Fatalf("address enumeration failed: %v", err)
		}
		after, err := snapshotHostInterfaceTable()
		if err != nil {
			t.Skipf("this host's interface table cannot be read: %v", err)
		}
		if hostInterfaceTablesEqual(before, after) {
			interfaceCount = len(before)
			stable = true
		}
	}
	if !stable {
		t.Skip("this host's interface table changed during every allocation measurement")
	}
	t.Logf("the table of %d interfaces allocates %d bytes; the interfaces alone %d and every address %d",
		interfaceCount, tableByteCount, interfacesByteCount, addrsByteCount)
	if interfacesByteCount+2*addrsByteCount < tableByteCount {
		t.Fatalf("the table of %d interfaces allocates %d bytes, more than the interfaces (%d) and twice every address (%d)",
			interfaceCount, tableByteCount, interfacesByteCount, addrsByteCount)
	}
}

// Each interface holds the addresses net.Interface.Addrs gives it, in order.
func TestHostInterfaceTableHoldsWhatNetGives(t *testing.T) {
	type ifaceSnapshot struct {
		name  string
		flags net.Flags
		addrs []string
	}
	addrStrings := func(addrs []net.Addr) []string {
		values := make([]string, 0, len(addrs))
		for _, addr := range addrs {
			values = append(values, addr.String())
		}
		return values
	}
	snapshotNet := func() ([]ifaceSnapshot, error) {
		interfaces, err := net.Interfaces()
		if err != nil {
			return nil, err
		}
		out := make([]ifaceSnapshot, len(interfaces))
		for i, iface := range interfaces {
			addrs, err := iface.Addrs()
			if err != nil {
				return nil, err
			}
			out[i] = ifaceSnapshot{
				name:  iface.Name,
				flags: iface.Flags,
				addrs: addrStrings(addrs),
			}
		}
		return out, nil
	}
	snapshotsEqual := func(a, b []ifaceSnapshot) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i].name != b[i].name || a[i].flags != b[i].flags || !slices.Equal(a[i].addrs, b[i].addrs) {
				return false
			}
		}
		return true
	}

	var baseline []ifaceSnapshot
	var probed []controlFamilyInterface
	stable := false
	for range 5 {
		before, err := snapshotNet()
		if err != nil {
			t.Skipf("this host's interface table cannot be read: %v", err)
		}
		got, err := hostControlFamilyInterfaces()
		if err != nil {
			t.Fatal(err)
		}
		after, err := snapshotNet()
		if err != nil {
			t.Skipf("this host's interface table cannot be read: %v", err)
		}
		if snapshotsEqual(before, after) {
			baseline = before
			probed = got
			stable = true
			break
		}
	}
	if !stable {
		t.Skip("this host's interface table changed during every probe attempt")
	}
	if len(probed) != len(baseline) {
		t.Fatalf("the table has %d interfaces, net gives %d", len(probed), len(baseline))
	}
	for i, iface := range baseline {
		if probed[i].name != iface.name || probed[i].flags != iface.flags {
			t.Fatalf("interface %d differs from net's", i)
		}
		if !slices.Equal(addrStrings(probed[i].addrs), iface.addrs) {
			t.Fatalf("interface %d holds %d addresses that are not the %d net gives", i, len(probed[i].addrs), len(iface.addrs))
		}
	}
}
