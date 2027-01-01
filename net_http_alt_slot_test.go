package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type altSlotTestBody struct {
	reads  atomic.Int32
	closed atomic.Bool
}

func (self *altSlotTestBody) Read([]byte) (int, error) {
	self.reads.Add(1)
	return 0, io.EOF
}

func (self *altSlotTestBody) Close() error {
	self.closed.Store(true)
	return nil
}

// The alt client admits one request per transport (memory bound). A request
// that cannot get that slot must not spend its deadline queued behind the
// request holding it: it moves on while nothing of it was written.
func TestAltSlotBusyDoesNotHoldQueuedRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &altQuicBoundedTransport{slot: make(chan struct{}, 1)}
		transport.slot <- struct{}{}
		defer func() { <-transport.slot }()

		body := &altSlotTestBody{}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.example/upload", body)
		if err != nil {
			t.Fatal(err)
		}
		request.ContentLength = 4

		start := time.Now()
		done := make(chan error, 1)
		go func() {
			_, err := transport.RoundTrip(request)
			done <- err
		}()
		err = <-done
		took := time.Since(start)
		if took != altSlotWaitTimeout {
			t.Fatalf("a queued request moved on after %s, want %s: %v", took, altSlotWaitTimeout, err)
		}
		if !errors.Is(err, errAltRequestSlotBusy) {
			t.Fatalf("a queued request failed with %v, want the slot-busy refusal", err)
		}
		if body.reads.Load() != 0 {
			t.Fatalf("the queued request read its body %d times", body.reads.Load())
		}
		if !body.closed.Load() {
			t.Fatal("RoundTrip did not close the queued request body")
		}
		select {
		case transport.slot <- struct{}{}:
			t.Fatal("the queued request took the slot another request held")
		default:
		}
		if len(transport.slot) != 1 || cap(transport.slot) != 1 {
			t.Fatalf("the slot bound changed: len=%d cap=%d", len(transport.slot), cap(transport.slot))
		}
	})
}

func TestClientDialerAltRefusalIsNoVerdict(t *testing.T) {
	for _, failure := range []error{
		errAltRequestSlotBusy,
		fmt.Errorf("synthetic refusal: %w", errAltRequestSlotBusy),
		errAltRequestMemory,
		&AltQuicUnsupportedRequestError{Feature: "CONNECT tunnels"},
		errors.Join(errAltRequestSlotBusy, errAltRequestMemory),
	} {
		dialer := &clientDialer{}
		dialer.Update(t.Context(), failure, 0)
		if dialer.errorCount != 0 || !dialer.lastErrorTime.IsZero() || dialer.successCount != 0 {
			t.Fatalf("%v counted as a route outcome", failure)
		}
	}
	hard := errors.New("synthetic physical failure")
	dialer := &clientDialer{}
	dialer.Update(t.Context(), errors.Join(errAltRequestSlotBusy, hard), 0)
	if dialer.errorCount != 1 || dialer.lastErrorTime.IsZero() || dialer.successCount != 0 {
		t.Fatal("a joined hard failure was hidden by an alt refusal")
	}
}

// A stalled alt request holding the transport's one slot does not hold up a
// queued POST: the POST leaves alt soon and is answered on the next route,
// with nothing of it written on alt and no verdict against the alt dialer.
func TestAltH3StalledRequestDoesNotHoldUpQueuedPost(t *testing.T) {
	requestTimeout := 15 * time.Second
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		var altRequestCount, otherRequestCount atomic.Int32
		entered := make(chan struct{})
		enteredOnce := sync.Once{}
		release := make(chan struct{})
		releaseOnce := sync.Once{}
		defer releaseOnce.Do(func() { close(release) })
		newAltFailureApi(t, network, authority, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			altRequestCount.Add(1)
			if r.URL.Path != "/stall" {
				io.WriteString(w, "alt answer")
				return
			}
			enteredOnce.Do(func() { close(entered) })
			select {
			case <-release:
				io.WriteString(w, "first answer")
			case <-r.Context().Done():
			}
		}))
		altClient := newAltFailureClient(t, network, authority)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientStrategySettings()
		settings.RequestTimeout = requestTimeout
		strategy := &ClientStrategy{
			ctx:               ctx,
			log:               NewNoopLogger(),
			settings:          settings,
			dialers:           map[*clientDialer]bool{},
			extenderIpSecrets: map[netip.Addr]string{},
		}
		var otherPayload atomic.Value
		otherClient := &http.Client{Transport: serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			otherRequestCount.Add(1)
			var payload []byte
			if request.Body != nil {
				payload, _ = io.ReadAll(request.Body)
			}
			otherPayload.Store(string(payload))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("other answer")),
				Request:    request,
			}, nil
		})}
		altDialer := &clientDialer{
			minimumWeight:   1,
			priority:        0,
			settings:        settings,
			successCount:    1,
			lastSuccessTime: time.Now(),
			httpClient:      altClient,
			altRoute:        true,
		}
		otherDialer := &clientDialer{
			minimumWeight:   1,
			priority:        1,
			settings:        settings,
			successCount:    1,
			lastSuccessTime: time.Now(),
			httpClient:      otherClient,
		}
		strategy.dialers[altDialer] = true
		strategy.dialers[otherDialer] = true

		type outcome struct {
			result *httpResult
			err    error
			took   time.Duration
		}
		run := func(method, path, payload string) <-chan outcome {
			done := make(chan outcome, 1)
			go func() {
				var body io.Reader
				if method == http.MethodPost {
					body = strings.NewReader(payload)
				}
				request, err := http.NewRequestWithContext(ctx, method, "https://"+altFailureApiHost+path, body)
				if err != nil {
					done <- outcome{err: err}
					return
				}
				hello, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
				if err != nil {
					done <- outcome{err: err}
					return
				}
				start := time.Now()
				result, err := strategy.HttpSerial(request, hello)
				done <- outcome{result: result, err: err, took: time.Since(start)}
			}()
			return done
		}

		firstDone := run(http.MethodGet, "/stall", "")
		select {
		case <-entered:
		case end := <-firstDone:
			t.Fatalf("the first request ended before it held the alt slot: %v", end.err)
		}

		queued := <-run(http.MethodPost, "/queued", "queued-payload")
		if queued.err != nil || queued.result == nil || string(queued.result.bodyBytes) != "other answer" {
			t.Fatalf("the queued POST answered %v, err %v", queued.result, queued.err)
		}
		if queued.took != altSlotWaitTimeout {
			t.Fatalf("the queued POST moved on after %s, want %s", queued.took, altSlotWaitTimeout)
		}
		if otherRequestCount.Load() != 1 || otherPayload.Load() != "queued-payload" {
			t.Fatalf("the next route saw %d requests with body %v", otherRequestCount.Load(), otherPayload.Load())
		}
		if altRequestCount.Load() != 1 {
			t.Fatalf("alt saw %d requests while the first held its slot, want 1", altRequestCount.Load())
		}
		if altDialer.errorCount != 0 || !altDialer.lastErrorTime.IsZero() {
			t.Fatalf("the slot-busy refusal counted against alt: errors=%d lastError=%s", altDialer.errorCount, altDialer.lastErrorTime)
		}

		releaseOnce.Do(func() { close(release) })
		first := <-firstDone
		if first.err != nil || first.result == nil || string(first.result.bodyBytes) != "first answer" {
			t.Fatalf("the stalled request answered %v, err %v", first.result, first.err)
		}
	})
}
