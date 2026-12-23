package connect

import (
	"fmt"
	"testing"
	"time"
)

func TestDirectoryProofRetention(t *testing.T) {
	for _, serve := range []bool{false, true} {
		clock := newTestClock()
		d, root := newTestExtenderDirectory(t, clock, nil)
		if serve {
			release := d.ServePostQuantumProofs()
			defer release()
		}
		key := newTestExtenderKey(t)
		now := clock.Now()
		r := signTestRecord(t, root, key, now, now.Add(time.Hour), testExtenderAddress("192.0.2.16"))
		v := signTestRevocation(t, root, key, now.Add(time.Minute))
		r.PostQuantumProof = make([]byte, 4096)
		v.PostQuantumProof = make([]byte, 4096)
		if _, err := d.ApplyRecord(r, ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
		if _, err := d.ApplyRevocation(v); err != nil {
			t.Fatal(err)
		}
		d.stateLock.Lock()
		entry := d.keyHexRecords[fmt.Sprintf("%x", key)]
		record, revocation, err := entry.storeBytesWithLock()
		d.stateLock.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if (len(extenderRecordFromStoreBytes(record).PostQuantumProof) > 0) != serve || (len(extenderRevocationFromStoreBytes(revocation).PostQuantumProof) > 0) != serve {
			t.Fatalf("proof retention, serving %v", serve)
		}
		if len(r.PostQuantumProof) != 4096 || len(v.PostQuantumProof) != 4096 {
			t.Fatal("mutated caller envelope")
		}
	}
}
