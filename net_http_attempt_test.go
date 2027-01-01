package connect

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type testRoundTripper func(*http.Request) (*http.Response, error)

func (self testRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return self(request)
}

// A strategy whose only dialers send api requests to the round trippers, tried
// in the order given. Each dialer starts with a success, so no hello runs first.
func testRoundTripStrategy(t *testing.T, roundTrippers ...testRoundTripper) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.EnableNormal = false
	settings.EnableResilient = false
	clientStrategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(clientStrategy.Close)
	clientStrategy.mutex.Lock()
	defer clientStrategy.mutex.Unlock()
	clientStrategy.dialers = map[*clientDialer]bool{}
	for i, roundTripper := range roundTrippers {
		clientStrategy.dialers[&clientDialer{
			log:             NewNoopLogger(),
			description:     "test",
			minimumWeight:   1.0,
			priority:        i,
			successCount:    1,
			lastSuccessTime: time.Now(),
			httpClient:      &http.Client{Transport: roundTripper},
			settings:        clientStrategy.settings,
		}] = true
	}
	return clientStrategy
}

// reads the whole body, closes it and fails, as a route that breaks after the
// upload does
func testConsumeAndFail(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		io.ReadAll(request.Body)
		request.Body.Close()
	}
	return nil, errors.New("synthetic reset after the upload")
}

func testEcho(request *http.Request) (*http.Response, error) {
	var payload []byte
	if request.Body != nil {
		var err error
		if payload, err = io.ReadAll(request.Body); err != nil {
			return nil, err
		}
		request.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(string(payload))),
		Request:    request,
	}, nil
}

func testPost(t *testing.T, ctx context.Context, payload string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.space.example/x", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// Each attempt reads its own copy of the body.
func TestHttpStrategyGivesEveryAttemptTheWholeBody(t *testing.T) {
	for _, name := range []string{"parallel", "serial"} {
		t.Run(name, func(t *testing.T) {
			clientStrategy := testRoundTripStrategy(t, testConsumeAndFail, testEcho)
			request := testPost(t, t.Context(), "whole body")
			var result *httpResult
			var err error
			if name == "parallel" {
				result, err = clientStrategy.HttpParallel(request)
			} else {
				result, err = clientStrategy.HttpSerial(request, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(result.bodyBytes) != "whole body" {
				t.Fatalf("the second attempt sent %q", result.bodyBytes)
			}
		})
	}
}

// A body that cannot be rebuilt is refused before any route reads it.
func TestHttpStrategyRefusesABodyItCannotReplay(t *testing.T) {
	sent := 0
	clientStrategy := testRoundTripStrategy(t, func(request *http.Request) (*http.Response, error) {
		sent += 1
		return testEcho(request)
	})
	once := func() *http.Request {
		request := testPost(t, t.Context(), "once")
		request.GetBody = nil
		return request
	}
	for name, send := range map[string]func() (*httpResult, error){
		"parallel": func() (*httpResult, error) {
			return clientStrategy.HttpParallel(once())
		},
		"serial": func() (*httpResult, error) {
			return clientStrategy.HttpSerial(once(), nil)
		},
		"serial hello": func() (*httpResult, error) {
			return clientStrategy.HttpSerial(testPost(t, t.Context(), "again"), once())
		},
	} {
		if _, err := send(); err == nil || !strings.Contains(err.Error(), "not replayable") {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if sent != 0 {
		t.Fatalf("%d attempts were made", sent)
	}
}

// A dialer whose api requests go to the round tripper, tried in the order of
// the priorities.
func testRoundTripDialer(description string, priority int, roundTripper http.RoundTripper) *clientDialer {
	return &clientDialer{
		log:               NewNoopLogger(),
		description:       description,
		minimumWeight:     1.0,
		priority:          priority,
		httpClientFactory: func() *http.Client { return &http.Client{Transport: roundTripper} },
	}
}

func testStrategyWithDialers(t *testing.T, settings *ClientStrategySettings, dialers ...*clientDialer) *ClientStrategy {
	t.Helper()
	settings.Log = NewNoopLogger()
	settings.EnableNormal = false
	settings.EnableResilient = false
	settings.AltUrl = ""
	clientStrategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(clientStrategy.Close)
	clientStrategy.mutex.Lock()
	defer clientStrategy.mutex.Unlock()
	clientStrategy.dialers = map[*clientDialer]bool{}
	for _, dialer := range dialers {
		clientStrategy.dialers[dialer] = true
	}
	return clientStrategy
}

// Each attempt reads its own copy of the body.
func TestHttpSerialGivesEveryAttemptTheWholeBody(t *testing.T) {
	clientStrategy := testStrategyWithDialers(t, DefaultClientStrategySettings(),
		testRoundTripDialer("normal", 25, testRoundTripper(testConsumeAndFail)),
		testRoundTripDialer("fragment", 50, testRoundTripper(testEcho)),
	)
	result, err := clientStrategy.HttpSerial(testPostTo(t, t.Context(), "https://api.space.example/x", "whole body"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(result.bodyBytes) != "whole body" {
		t.Fatalf("the second attempt sent %q", result.bodyBytes)
	}
}

func TestHttpParallelGivesEveryAttemptTheWholeBody(t *testing.T) {
	consumed := make(chan struct{})
	clientStrategy := testStrategyWithDialers(t, DefaultClientStrategySettings(),
		testRoundTripDialer("normal", 25, testRoundTripper(func(request *http.Request) (*http.Response, error) {
			defer close(consumed)
			return testConsumeAndFail(request)
		})),
		testRoundTripDialer("fragment", 50, testRoundTripper(func(request *http.Request) (*http.Response, error) {
			select {
			case <-consumed:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			return testEcho(request)
		})),
	)
	result, err := clientStrategy.HttpParallel(testPostTo(t, t.Context(), "https://api.space.example/x", "whole body"))
	if err != nil {
		t.Fatal(err)
	}
	if string(result.bodyBytes) != "whole body" {
		t.Fatalf("the second attempt sent %q", result.bodyBytes)
	}
}

// The body arrives complete at an http3 server after another route consumed it
// and failed.
func TestAltPostArrivesCompleteAfterAFailedFirstAttempt(t *testing.T) {
	payload := strings.Repeat("p", altMaxUploadBytes/2)
	client, _ := newAltMemoryFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Write(received)
	}))
	for name, dialers := range map[string][]*clientDialer{
		"first attempt": {testRoundTripDialer("alt h3", 60, client.Transport)},
		"after a failed attempt": {
			testRoundTripDialer("normal", 25, testRoundTripper(testConsumeAndFail)),
			testRoundTripDialer("alt h3", 60, client.Transport),
		},
	} {
		clientStrategy := testStrategyWithDialers(t, DefaultClientStrategySettings(), dialers...)
		result, err := clientStrategy.HttpSerial(testPostTo(t, t.Context(), "https://"+testAltApiHost+"/x", payload), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if result.response.StatusCode != http.StatusOK || string(result.bodyBytes) != payload {
			t.Fatalf("%s: %d, %d of %d bytes", name, result.response.StatusCode, len(result.bodyBytes), len(payload))
		}
	}
}

func testPostTo(t *testing.T, ctx context.Context, url string, payload string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	return request
}
