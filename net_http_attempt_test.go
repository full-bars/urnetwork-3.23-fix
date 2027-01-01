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
