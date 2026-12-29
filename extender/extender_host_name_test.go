// What an extender forwards to under a `*.` pattern (EXTENDER.md A5): a client chooses
// everything in front of the pattern's suffix, so the name must be a host name and not
// just end like one.

package extender

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The pattern these tests allow, and names under it that are not host names.
const (
	testHostNameExact   = "dest.example"
	testHostNamePattern = "*.dest.example"
)

var testNamesThatAreNotHostNames = []string{
	"line\nbreak.dest.example",
	"line\r\nbreak.dest.example",
	"with space.dest.example",
	"with\ttab.dest.example",
	"[brackets] and words.dest.example",
	"percent%41.dest.example",
	"quote\".dest.example",
	"colon:443.dest.example",
	"slash/path.dest.example",
	"under_score.dest.example",
	"null\x00byte.dest.example",
	"café.dest.example",
	".dest.example",
	"a..dest.example",
	strings.Repeat("a", 64) + ".dest.example",
	strings.Repeat("a.", 124) + "dest.example",
}

// A name under a pattern is allowed only if it is a host name, in any case, at any depth.
// A name the operator wrote out is the operator's text, and is matched as it is.
func TestExtenderIsAllowedHostUnderAPatternMustBeAHostName(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := NewExtenderServer(
		ctx,
		nil,
		[]string{testHostNameExact, testHostNamePattern, "2001:db8::1", "operator_named.example"},
		nil,
		nil,
		DefaultExtenderSettings(),
	)
	defer server.CloseAndWait()

	for _, host := range testNamesThatAreNotHostNames {
		if server.IsAllowedHost(host) {
			t.Errorf("%q is allowed", host)
		}
	}
	for _, host := range []string{
		testHostNameExact,
		"sub.dest.example",
		"a.b.dest.example",
		"API.dest.example",
		"with-hyphen.dest.example",
		"203-0-113-7.dest.example",
		strings.Repeat("a", 63) + ".dest.example",
		"2001:db8::1",
		"operator_named.example",
	} {
		if !server.IsAllowedHost(host) {
			t.Errorf("%q is refused", host)
		}
	}
}

// Whether a request's destination was dialed, for a test that expects it was not, or that
// it was as written. Safe for concurrent use: the dial runs on the connection's goroutine.
type testHostDials struct {
	stateLock sync.Mutex
	addresses []string
}

func (self *testHostDials) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.addresses = append(self.addresses, address)
	}()
	return testErrorQuotingDial(ctx, network, address)
}

func (self *testHostDials) dialed() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string{}, self.addresses...)
}

// A fixture that allows the pattern, and whose every dial is recorded and fails.
func newTestHostNameFixture(t *testing.T, configure func(settings *ExtenderSettings)) (*extenderFixture, *testHostDials) {
	t.Helper()
	dials := &testHostDials{}
	fixture := newExtenderFixtureWithSetup(
		t,
		"127.0.0.1",
		[]string{testSecret},
		[]string{testHostNamePattern},
		func(_ *extenderFixture, settings *ExtenderSettings) {
			settings.DialContext = dials.dial
			settings.DialPacketContext = dials.dial
			if configure != nil {
				configure(settings)
			}
		},
	)
	return fixture, dials
}

// A name that is no host name is refused where every other destination is, on every carrier
// and either way of forwarding, before anything is dialed. So it reaches none of the stages
// that keep their whole error, and the refusal does not repeat it.
func TestExtenderRefusesADestinationThatIsNoHostName(t *testing.T) {
	const notAHostName = "line\nbreak.dest.example"
	expectRefused := func(t *testing.T, fixture *extenderFixture, dials *testHostDials, err error) {
		t.Helper()
		var refusedErr *connect.ExtenderRefusedError
		if !errors.As(err, &refusedErr) || refusedErr.StatusCode != http.StatusForbidden {
			t.Fatalf("the request got %v, expected a 403", err)
		}
		reported := waitForFixtureError(t, fixture, "destination authorization")
		testExpectErrorHoldsNone(t, errors.Unwrap(reported), "line", "break")
		if addresses := dials.dialed(); 0 < len(addresses) {
			t.Fatalf("the extender dialed %q", addresses)
		}
		for _, otherErr := range drainFixtureErrors(fixture) {
			if strings.Contains(otherErr.Error(), "break") {
				t.Fatalf("heard %q", otherErr)
			}
		}
	}

	for _, c := range []struct {
		description string
		carrier     string
		datagram    bool
		configure   func(settings *ExtenderSettings)
	}{
		{description: "a stream on tcp", carrier: connect.ExtenderCarrierTcp},
		{description: "a stream on quic", carrier: connect.ExtenderCarrierQuic},
		{description: "a stream on dns", carrier: connect.ExtenderCarrierDns},
		{description: "a datagram relay on tcp", carrier: connect.ExtenderCarrierTcp, datagram: true},
		{description: "a datagram relay on quic", carrier: connect.ExtenderCarrierQuic, datagram: true},
		{
			description: "a stream with a hop to relay to",
			carrier:     connect.ExtenderCarrierTcp,
			configure: func(settings *ExtenderSettings) {
				settings.NLayerHops = []*connect.ExtenderConfig{testErrorHop}
			},
		},
	} {
		t.Run(c.description, func(t *testing.T) {
			fixture, dials := newTestHostNameFixture(t, c.configure)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			conn, _, err := connect.DialExtender(ctx, fixture.connectSettings(), fixture.extenderConfig(c.carrier), &connect.ExtenderDial{
				DestinationHost: notAHostName,
				DestinationPort: 443,
				Datagram:        c.datagram,
			})
			if conn != nil {
				conn.Close()
			}
			expectRefused(t, fixture, dials, err)
		})
	}

	t.Run("the first release's framing", func(t *testing.T) {
		fixture, dials := newTestHostNameFixture(t, nil)
		if err := sendV1Header(t, fixture, testExtenderHeaderBytes(t, notAHostName, 443, testSecret)); err == nil {
			t.Fatal("the header was not refused")
		}
		reported := waitForFixtureError(t, fixture, "destination authorization")
		testExpectErrorHoldsNone(t, errors.Unwrap(reported), "line", "break")
		if addresses := dials.dialed(); 0 < len(addresses) {
			t.Fatalf("the extender dialed %q", addresses)
		}
	})

}
