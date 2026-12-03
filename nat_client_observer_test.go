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

func TestNATClientObserverClearDrainsInFlight(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var recorded int
	var mu sync.Mutex
	var once sync.Once
	SetNATClientObserver(func(id Id, when time.Time) {
		once.Do(func() {
			close(entered)
			<-release
		})
		mu.Lock()
		recorded++
		mu.Unlock()
	})
	defer func() { unblock(); SetNATClientObserver(nil) }()

	bw := &ProxyBandwidth{}
	path := TransferPath{SourceId: Id{9}}
	at := time.Unix(456, 0)
	go bw.AddSession(path, at)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("observer callback never entered")
	}

	cleared := make(chan struct{})
	go func() {
		SetNATClientObserver(nil)
		close(cleared)
	}()

	select {
	case <-cleared:
		t.Fatal("SetNATClientObserver(nil) returned while an in-flight callback was still running")
	case <-time.After(30 * time.Millisecond):
	}

	unblock()
	select {
	case <-cleared:
	case <-time.After(time.Second):
		t.Fatal("SetNATClientObserver(nil) did not return after callback finished")
	}

	mu.Lock()
	got := recorded
	mu.Unlock()
	if got != 1 {
		t.Fatalf("recorded = %d, want 1", got)
	}

	// Observations after clear must not invoke the old observer.
	bw.AddSession(path, at)
	mu.Lock()
	gotAfter := recorded
	mu.Unlock()
	if gotAfter != 1 {
		t.Fatalf("recorded after clear = %d, want 1", gotAfter)
	}
}
