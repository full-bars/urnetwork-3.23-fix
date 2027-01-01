package connect

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// The first byte has been written, but the uploader cannot finish or write its
// second byte until the test has observed a real peer STOP_SENDING.
type altPeerStoppedUploadBody struct {
	first, second            bool
	writeAfterStop           bool
	finalErr                 error
	waiting, release, closed chan struct{}
	waitOnce, closeOnce      sync.Once
}

func (b *altPeerStoppedUploadBody) Read(p []byte) (int, error) {
	if !b.first {
		b.first = true
		p[0] = 'x'
		return 1, nil
	}
	b.waitOnce.Do(func() { close(b.waiting) })
	select {
	case <-b.release:
	case <-b.closed:
		return 0, context.Canceled
	}
	if b.writeAfterStop && !b.second {
		b.second = true
		p[0] = 'y'
		return 1, nil
	}
	if b.finalErr != nil {
		return 0, b.finalErr
	}
	return 0, io.EOF
}

func (b *altPeerStoppedUploadBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

func waitAltStopEvent(t *testing.T, event <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-event:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func newAltStoppedResponseFixture(t *testing.T, body *altPeerStoppedUploadBody, stop bool) (*http.Client, *atomic.Int32) {
	t.Helper()
	return newAltMemoryFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			io.WriteString(w, "next")
			return
		}
		select {
		case <-body.waiting:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Length", "8")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		stream := w.(http3.HTTPStreamer).HTTPStream()
		defer stream.Close()
		if stop {
			stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeNoError))
		}
		select {
		case <-body.closed:
			stream.Write([]byte("survived"))
		case <-r.Context().Done():
		}
	}))
}

// A valid final response may stop the request upload. Hold its DATA until the
// upload worker has reacted, so cancelling the response on that send-side stop
// cannot hide behind a lucky response/upload scheduling order.
func TestAltMemoryPeerStoppedUploadPreservesResponseAndPool(t *testing.T) {
	for _, writeAfterStop := range []bool{false, true} {
		name := "close"
		if writeAfterStop {
			name = "write"
		}
		t.Run(name, func(t *testing.T) {
			body := &altPeerStoppedUploadBody{
				writeAfterStop: writeAfterStop,
				waiting:        make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{}),
			}
			release := sync.OnceFunc(func() { close(body.release) })
			defer release()
			client, hellos := newAltStoppedResponseFixture(t, body, true)
			request, _ := http.NewRequestWithContext(t.Context(), http.MethodPatch, "https://"+testAltApiHost+"/early", body)
			request.ContentLength = 1
			if writeAfterStop {
				request.ContentLength = 2
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			release()
			waitAltStopEvent(t, body.closed, "upload worker closing its body")
			payload, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || string(payload) != "survived" {
				t.Fatalf("peer upload stop destroyed the final response: body=%q err=%v", payload, err)
			}
			waitAltMemorySlot(t, client)
			next, err := client.Get("https://" + testAltApiHost + "/next")
			if err != nil {
				t.Fatal(err)
			}
			payload, err = io.ReadAll(next.Body)
			next.Body.Close()
			if err != nil || strings.TrimSpace(string(payload)) != "next" {
				t.Fatalf("next request: body=%q err=%v", payload, err)
			}
			waitAltMemorySlot(t, client)
			if hellos.Load() != 1 {
				t.Fatalf("peer upload stop unnecessarily retired the pooled connection: %d", hellos.Load())
			}
		})
	}
}

// Closing an early response intentionally stops its still-blocked upload, but
// is not a request-context cancellation or an independent body-reader error.
func TestAltMemoryResponseCloseStopsUploadAndReusesPool(t *testing.T) {
	body := &altPeerStoppedUploadBody{waiting: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	client, hellos := newAltStoppedResponseFixture(t, body, false)
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodPatch, "https://"+testAltApiHost+"/early", body)
	request.ContentLength = 1
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	waitAltStopEvent(t, body.closed, "response close stopping the upload reader")
	waitAltMemorySlot(t, client)
	next, err := client.Get("https://" + testAltApiHost + "/next")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, next.Body)
	next.Body.Close()
	waitAltMemorySlot(t, client)
	if hellos.Load() != 1 {
		t.Fatalf("response close lost pooling: %d", hellos.Load())
	}
}
