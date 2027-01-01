package connect

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// the api requests a route delivered, by method
type testDeliveries struct {
	posts atomic.Int32
	gets  atomic.Int32
}

func (self *testDeliveries) answer(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodPost {
		self.posts.Add(1)
	} else {
		self.gets.Add(1)
	}
	return testEcho(request)
}

// udp that is silently dropped: nothing is written and nothing answers
func testSilentRoute(request *http.Request) (*http.Response, error) {
	<-request.Context().Done()
	return nil, request.Context().Err()
}

func testAltRouteDialer(description string, roundTripper testRoundTripper) *clientDialer {
	dialer := testRoundTripDialer(description, 60, roundTripper)
	dialer.altRoute = true
	return dialer
}

// A short tcp outage leaves every tcp dialer failed, and udp is dropped. An
// alt route that never worked counts as healthy, and must not take the whole
// request from the tcp routes that work again.
func TestSilentAltRouteDoesNotStopTcpRecovery(t *testing.T) {
	url := "https://api.space.example/x"
	for name, send := range map[string]func(*testing.T, *ClientStrategy) error{
		"serial post": func(t *testing.T, clientStrategy *ClientStrategy) error {
			hello, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
			_, err := clientStrategy.HttpSerial(testPostTo(t, t.Context(), url, "once"), hello)
			return err
		},
		"single attempt post": func(t *testing.T, clientStrategy *ClientStrategy) error {
			ctx := WithSinglePostAttempt(t.Context())
			hello, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			_, err := clientStrategy.HttpSerial(testPostTo(t, ctx, url, "once"), hello)
			return err
		},
		"serial get": func(t *testing.T, clientStrategy *ClientStrategy) error {
			request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
			hello, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
			_, err := clientStrategy.HttpSerial(request, hello)
			return err
		},
		"parallel get": func(t *testing.T, clientStrategy *ClientStrategy) error {
			request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
			_, err := clientStrategy.HttpParallel(request)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deliveries := &testDeliveries{}
				tcp := testRoundTripDialer("normal", 25, testRoundTripper(deliveries.answer))
				alt := testAltRouteDialer("alt h3", testSilentRoute)
				clientStrategy := testStrategyWithDialers(t, DefaultClientStrategySettings(), tcp, alt)
				tcp.Update(t.Context(), io.ErrUnexpectedEOF, time.Millisecond)
				time.Sleep(time.Second)
				for i := range 2 {
					start := time.Now()
					if err := send(t, clientStrategy); err != nil {
						t.Fatalf("request %d: %v", i, err)
					}
					if took := time.Since(start); 5*time.Second < took {
						t.Fatalf("request %d took %s", i, took)
					}
				}
				if strings.HasSuffix(name, "post") && deliveries.posts.Load() != 2 {
					t.Fatalf("%d posts were delivered for 2 requests", deliveries.posts.Load())
				}
				// ends the attempts still out on the silent route
				clientStrategy.Close()
				time.Sleep(time.Minute)
			})
		})
	}
}

// The alt route still takes over where tcp does not answer.
func TestUnprovenAltRouteIsTriedWhenTcpIsDown(t *testing.T) {
	url := "https://api.space.example/x"
	for name, broken := range map[string]testRoundTripper{
		// as a dial that reaches its connect timeout
		"tcp silent": func(request *http.Request) (*http.Response, error) {
			select {
			case <-time.After(5 * time.Second):
				return nil, context.DeadlineExceeded
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
		},
		"tcp refused": testConsumeAndFail,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deliveries := &testDeliveries{}
				clientStrategy := testStrategyWithDialers(t, DefaultClientStrategySettings(),
					testRoundTripDialer("normal", 25, broken),
					testAltRouteDialer("alt h3", deliveries.answer),
				)
				hello, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
				start := time.Now()
				result, err := clientStrategy.HttpSerial(testPostTo(t, t.Context(), url, "once"), hello)
				if err != nil {
					t.Fatal(err)
				}
				if string(result.bodyBytes) != "once" || deliveries.posts.Load() != 1 {
					t.Fatalf("body %q, posts %d", result.bodyBytes, deliveries.posts.Load())
				}
				if 10*time.Second < time.Since(start) {
					t.Fatalf("took %s", time.Since(start))
				}
				clientStrategy.Close()
				time.Sleep(time.Minute)
			})
		})
	}
}

// The alt handshake ends on its own well inside the request's time, so a route
// that worked once and is dropped now is recorded as failed and the request
// moves on.
func TestAltH3HandshakeGivesUpInsideTheRequestTimeout(t *testing.T) {
	altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		network.setRule(func(h3FakePacket) bool { return false })
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
		response, err := client.Do(request)
		if err == nil {
			response.Body.Close()
			t.Fatal("answered over a dropped path")
		}
		if took := time.Since(start); 10*time.Second < took {
			t.Fatalf("the handshake held the request for %s: %v", took, err)
		}
	})
}
