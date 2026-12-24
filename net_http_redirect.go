package connect

// An operation can pin its exact mutation endpoint without changing the shared
// client's redirect policy for any other request or dialer generation.

import (
	"context"
	"errors"
	"net"
	"net/http"
)

var errPlainHttpRefused = errors.New("plain http is refused on this route")

// The plain dial of a route that only carries tls (extender and vless). With
// no plain dial net/http and the websocket dialer would dial from the host,
// past the proxy.
func refusePlainDial(context.Context, string, string) (net.Conn, error) {
	return nil, errPlainHttpRefused
}

// The redirect policy of the api clients. A redirect from https to anything
// else is not followed, since it would send the request and its token in clear
// text; the caller gets the redirect response itself. The limit is net/http's
// default, which setting CheckRedirect replaces.
func apiCheckRedirect(request *http.Request, via []*http.Request) error {
	if 0 < len(via) && via[len(via)-1].URL.Scheme == "https" && request.URL.Scheme != "https" {
		return http.ErrUseLastResponse
	}
	if 10 <= len(via) {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

type httpRedirectsDisabledKey struct{}

// Disable redirects only for requests derived from this context. Retries keep
// the original URL, method, body and headers; they cannot allocate at a new URL.
func WithHttpRedirectsDisabled(ctx context.Context) context.Context {
	return context.WithValue(ctx, httpRedirectsDisabledKey{}, true)
}

func httpRedirectsDisabled(request *http.Request) bool {
	disabled, _ := request.Context().Value(httpRedirectsDisabledKey{}).(bool)
	return disabled
}

// A shallow per-request client copy retains the transport, jar and timeout;
// changing the cached client's CheckRedirect would race unrelated operations.
func httpClientForRequest(client *http.Client, request *http.Request) *http.Client {
	if !httpRedirectsDisabled(request) {
		return client
	}
	owned := *client
	owned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &owned
}

// Browser fetch follows redirects inside RoundTrip, before Client can inspect
// them. Go's js transport consumes this option instead of sending it as a wire
// header. Clone first because that transport deletes its internal option.
func httpBrowserRequestForRedirectPolicy(request *http.Request) *http.Request {
	if !httpRedirectsDisabled(request) {
		return request
	}
	owned := request.Clone(request.Context())
	if owned.Header == nil {
		owned.Header = make(http.Header)
	}
	owned.Header.Set("js.fetch:redirect", "error")
	return owned
}
