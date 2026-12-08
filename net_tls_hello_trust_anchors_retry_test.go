package connect

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"testing"

	utls "github.com/refraction-networking/utls"
)

func specHasTrustAnchors(spec *utls.ClientHelloSpec) bool {
	for _, extension := range spec.Extensions {
		if generic, ok := extension.(*utls.GenericExtension); ok && generic.Id == 0xca34 {
			return true
		}
	}
	return false
}

func TestChromeHelloSpecOmitsTheTrustAnchorsOnRequest(t *testing.T) {
	with, err := chromeClientHelloSpecWith(clientHttpNextProtos, true)
	if err != nil {
		t.Fatal(err)
	}
	without, err := chromeClientHelloSpecWith(clientHttpNextProtos, false)
	if err != nil {
		t.Fatal(err)
	}
	if !specHasTrustAnchors(with) || specHasTrustAnchors(without) {
		t.Fatalf("with=%v without=%v, want true and false", specHasTrustAnchors(with), specHasTrustAnchors(without))
	}
	if len(with.Extensions) != len(without.Extensions)+1 {
		t.Fatalf("the specs differ by %d extensions, want 1", len(with.Extensions)-len(without.Extensions))
	}
}

func TestDialRetriesWithoutTrustAnchorsAfterACertificateFailure(t *testing.T) {
	timeoutErr := errors.New("first attempt timed out")
	otherErr := errors.New("connection reset")

	// run makes a dial whose first call sends the extension and fails its
	// certificate check as told, and returns the error the dial reports
	run := func(sends, certFailed bool, firstErr error) (calls int, suppressedOnRetry bool, err error) {
		_, err = dialRetryingWithoutTrustAnchors(context.Background(), func(ctx context.Context) (net.Conn, error) {
			calls += 1
			if calls == 1 {
				if trace := trustAnchorTraceFrom(ctx); trace != nil {
					trace.sent.Store(sends)
					trace.certFailed.Store(certFailed)
				}
				return nil, firstErr
			}
			suppressedOnRetry = trustAnchorsSuppressed(ctx)
			return nil, nil
		})
		return
	}

	if calls, suppressed, err := run(true, true, &tls.CertificateVerificationError{Err: errors.New("unknown authority")}); calls != 2 || !suppressed || err != nil {
		t.Fatalf("sent and failed the check: calls=%d suppressed=%v err=%v, want 2 true nil", calls, suppressed, err)
	}
	// the family fallback reports the first attempt's timeout when the other
	// family failed the check
	if calls, suppressed, err := run(true, true, timeoutErr); calls != 2 || !suppressed || err != nil {
		t.Fatalf("the check failed behind a timeout: calls=%d suppressed=%v err=%v, want 2 true nil", calls, suppressed, err)
	}
	if calls, _, err := run(false, false, otherErr); calls != 1 || !errors.Is(err, otherErr) {
		t.Fatalf("a hello that carried no extension: calls=%d err=%v, want one call and the error", calls, err)
	}
	if calls, _, err := run(true, false, otherErr); calls != 1 || !errors.Is(err, otherErr) {
		t.Fatalf("another error: calls=%d err=%v, want one call and the error", calls, err)
	}

	// a failure of the retry is returned and not retried again
	calls := 0
	_, err := dialRetryingWithoutTrustAnchors(context.Background(), func(ctx context.Context) (net.Conn, error) {
		calls += 1
		if trace := trustAnchorTraceFrom(ctx); trace != nil {
			trace.sent.Store(true)
			trace.certFailed.Store(true)
		}
		return nil, otherErr
	})
	if calls != 2 || !errors.Is(err, otherErr) {
		t.Fatalf("a retry that fails again: calls=%d err=%v, want 2 and the error", calls, err)
	}

	// a cancelled dial is not retried
	ctx, cancel := context.WithCancel(context.Background())
	calls = 0
	_, _ = dialRetryingWithoutTrustAnchors(ctx, func(ctx context.Context) (net.Conn, error) {
		calls += 1
		trustAnchorTraceFrom(ctx).sent.Store(true)
		trustAnchorTraceFrom(ctx).certFailed.Store(true)
		cancel()
		return nil, otherErr
	})
	if calls != 1 {
		t.Fatalf("a cancelled dial made %d calls, want 1", calls)
	}
}

// A handshake over a pipe records that it sent the trust anchors extension, and
// leaves it out when the context suppresses it. The peer reads the hello and
// hangs up, so the handshake fails after the hello went out.
func TestHandshakerSendsAndSuppressesTheTrustAnchors(t *testing.T) {
	hasExtension := func(suppress bool) (sent bool, onWire bool) {
		client, server := net.Pipe()
		defer server.Close()
		captured := make(chan []byte, 1)
		go func() {
			buffer := make([]byte, 16384)
			n, _ := server.Read(buffer)
			captured <- buffer[:n]
			server.Close()
		}()
		ctx := context.Background()
		trace := &trustAnchorTrace{}
		ctx = context.WithValue(ctx, trustAnchorTraceKey{}, trace)
		if suppress {
			ctx = context.WithValue(ctx, trustAnchorContextKey{}, true)
		}
		handshaker := newClientTlsHandshaker(TlsClientHelloFingerprintChrome)
		config := newClientTlsConfig(&tls.Config{}, clientHttpNextProtos)
		config = config.Clone()
		config.ServerName = "example.com"
		if !handshaker.chrome(config) {
			t.Fatal("the Chrome hello does not apply to the test configuration")
		}
		if _, err := handshaker.handshake(ctx, client, config); err == nil {
			t.Fatal("the handshake succeeded against a peer that hung up")
		}
		hello := <-captured
		// the extension type 0xca34 followed by its 186 byte payload length
		return trace.sent.Load(), bytes.Contains(hello, []byte{0xca, 0x34, 0x00, 0xba})
	}
	if sent, onWire := hasExtension(false); !sent || !onWire {
		t.Fatalf("first dial: sent=%v onWire=%v, want true true", sent, onWire)
	}
	if sent, onWire := hasExtension(true); sent || onWire {
		t.Fatalf("suppressed dial: sent=%v onWire=%v, want false false", sent, onWire)
	}
}
