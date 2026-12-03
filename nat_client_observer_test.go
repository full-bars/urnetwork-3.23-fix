package connect

import (
	"sync"
	"testing"
	"time"
)

func TestNATClientObserver(t *testing.T) {
	var mu sync.Mutex
	var got []Id
	at := time.Unix(123, 0)
	SetNATClientObserver(func(id Id, when time.Time) {
		if !when.Equal(at) {
			t.Errorf("time = %v, want %v", when, at)
		}
		mu.Lock()
		got = append(got, id)
		mu.Unlock()
	})
	defer SetNATClientObserver(nil)
	bw := &ProxyBandwidth{}
	id := Id{1}
	path := TransferPath{SourceId: id}
	bw.AddSession(path, at)
	bw.AddSession(path, at) // separate buffers can open the same path
	bw.AddSession("non-NAT", at)
	SetNATClientObserver(nil)
	bw.AddSession(path, at)
	if len(got) != 2 || got[0] != id || got[1] != id {
		t.Fatalf("observations = %v", got)
	}
}
