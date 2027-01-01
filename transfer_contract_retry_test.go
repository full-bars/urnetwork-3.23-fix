package connect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func TestJitterContractRetryWaitStaysCenteredOnTheInterval(t *testing.T) {
	low := func(int64) int64 { return 0 }
	high := func(n int64) int64 { return n - 1 }

	if wait := jitterContractRetryWait(4*time.Second, 0.5, low); wait != 3*time.Second {
		t.Fatalf("low draw = %s, want 3s", wait)
	}
	if wait := jitterContractRetryWait(4*time.Second, 0.5, high); wait != 5*time.Second-1 {
		t.Fatalf("high draw = %s, want just under 5s", wait)
	}
	if wait := jitterContractRetryWait(4*time.Second, 0, low); wait != 4*time.Second {
		t.Fatalf("no jitter = %s, want the interval", wait)
	}
	if wait := jitterContractRetryWait(4*time.Second, 5, low); wait != 2*time.Second {
		t.Fatalf("fraction above 1 = %s, want half the interval", wait)
	}
}

func TestControlRateLimited(t *testing.T) {
	status := func(code int) error {
		return fmt.Errorf("control: %w", &HttpStatusError{StatusCode: code, Status: http.StatusText(code)})
	}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{status(http.StatusTooManyRequests), true},
		// a typed status wins over the words in its body
		{status(http.StatusInternalServerError), false},
		{errors.New("429 Too Many Requests: slow down"), true},
		{errors.New("connect control rejected: rate limit"), true},
		{errors.New("dial tcp 203.0.113.1:429: refused"), false},
	} {
		if got := controlRateLimited(c.err); got != c.want {
			t.Errorf("controlRateLimited(%v) = %t, want %t", c.err, got, c.want)
		}
	}
}

func TestCreateContractRateLimitBackoffDoublesToTheCap(t *testing.T) {
	for count, want := range map[int]time.Duration{
		0:  0,
		1:  5 * time.Second,
		2:  10 * time.Second,
		3:  10 * time.Second,
		99: 10 * time.Second,
	} {
		if got := createContractRateLimitBackoff(count, 5*time.Second, 10*time.Second); got != want {
			t.Errorf("count %d = %s, want %s", count, got, want)
		}
	}
}

type rateLimitOob struct {
	calls   atomic.Int64
	limited atomic.Bool
}

func (self *rateLimitOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	self.calls.Add(1)
	if self.limited.Load() {
		callback(nil, &HttpStatusError{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests"})
		return
	}
	callback(nil, nil)
}

func TestCreateContractRateLimitHoldsThisClientOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetBackendDegraded()
		defer resetBackendDegraded()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		// no jitter, so the hold ends at an exact time
		settings.ContractManagerSettings.CreateContractRateLimitJitter = 0

		oob := &rateLimitOob{}
		oob.limited.Store(true)
		client := NewClient(ctx, NewId(), oob, settings)
		defer client.Cancel()
		contractManager := client.ContractManager()
		key := ContractKey{Destination: DestinationId(NewId())}
		otherKey := ContractKey{Destination: DestinationId(NewId())}

		create := func(contractKey ContractKey, wantCalls int64) {
			t.Helper()
			contractManager.CreateContract(contractKey, 0, 0)
			if calls := oob.calls.Load(); calls != wantCalls {
				t.Fatalf("calls = %d, want %d", calls, wantCalls)
			}
		}

		create(key, 1)
		if fails := backendFails(); fails != 0 {
			t.Fatalf("a rate limit counted as %d backend failures", fails)
		}
		// held: nothing is sent, for any key
		create(key, 1)
		create(otherKey, 1)

		// the first hold is the minimum, the next consecutive one doubles
		time.Sleep(5 * time.Second)
		create(key, 2)
		time.Sleep(5 * time.Second)
		create(key, 2)
		time.Sleep(5 * time.Second)

		// a completed request ends the streak
		oob.limited.Store(false)
		create(key, 3)
		oob.limited.Store(true)
		create(key, 4)
		time.Sleep(5 * time.Second)
		create(key, 5)
	})
}

// A refusal of a request sent before the current hold began answers the same
// round of refusals, so it does not step the backoff.
func TestCreateContractRateLimitIgnoresRefusalsOfOlderRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.ContractManagerSettings.CreateContractRateLimitJitter = 0
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	contractManager := client.ContractManager()

	now := time.Now()
	sentHoldCount := contractManager.createContractRateLimitHoldCount()
	if hold := contractManager.noteCreateContractRateLimited(sentHoldCount, now); hold != 5*time.Second {
		t.Fatalf("first hold = %s", hold)
	}
	// arrives after that hold ended, but was sent before it began
	if hold := contractManager.noteCreateContractRateLimited(sentHoldCount, now.Add(6*time.Second)); hold != 0 {
		t.Fatalf("an older request started a hold of %s", hold)
	}
	if hold := contractManager.noteCreateContractRateLimited(contractManager.createContractRateLimitHoldCount(), now.Add(6*time.Second)); hold != 10*time.Second {
		t.Fatalf("second hold = %s, want 10s", hold)
	}
	// quiet for longer than the longest step starts over
	if hold := contractManager.noteCreateContractRateLimited(contractManager.createContractRateLimitHoldCount(), now.Add(time.Minute)); hold != 5*time.Second {
		t.Fatalf("hold after a quiet spell = %s, want 5s", hold)
	}
}

func TestNextCreateContractRetryInterval(t *testing.T) {
	interval := time.Second
	got := []time.Duration{interval}
	for range 4 {
		interval = nextCreateContractRetryInterval(interval, 5*time.Second)
		got = append(got, interval)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("schedule = %v, want %v", got, want)
		}
	}
	if fixed := nextCreateContractRetryInterval(5*time.Second, 0); fixed != 5*time.Second {
		t.Fatalf("no maximum = %s, want the interval unchanged", fixed)
	}
}

type failingTimesOob struct {
	sentAt chan time.Time
}

func (self *failingTimesOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	for _, frame := range frames {
		MessagePoolReturn(frame.MessageBytes)
	}
	self.sentAt <- time.Now()
	callback(nil, errors.New("unavailable"))
}

// A send that keeps failing must wait longer each time, up to the cap, instead
// of once a second from every client the platform refused together.
func TestControlSyncOobBacksOffBetweenFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		oob := &failingTimesOob{sentAt: make(chan time.Time, 64)}
		client := NewClient(ctx, NewId(), oob, settings)
		defer client.Cancel()

		controlSync := NewControlSyncOob(ctx, client, "test")
		defer controlSync.Close()
		frame, err := ToFrame(&protocol.SimpleMessage{Content: "x"}, DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		controlSync.Send(frame, nil)

		last := <-oob.sentAt
		for _, nominal := range []time.Duration{
			1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
			16 * time.Second, 30 * time.Second, 30 * time.Second,
		} {
			next := <-oob.sentAt
			if wait := next.Sub(last); wait < nominal/2 || nominal <= wait {
				t.Fatalf("wait = %s, want [%s, %s)", wait, nominal/2, nominal)
			}
			last = next
		}
	})
}
