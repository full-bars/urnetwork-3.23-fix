package connect

import (
	"errors"
	"net/http"
	"strings"
)

// A DoH redirect may change the path, but must not disclose the question to
// another server or send it over plaintext. An error makes this server fail.
func dohCheckRedirect(request *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 {
		return errors.New("missing DoH redirect origin")
	}
	origin := via[0].URL
	target := request.URL
	port := func(p string) string {
		if p == "" {
			return "443"
		}
		return p
	}
	if origin.Scheme != "https" || target.Scheme != "https" ||
		!strings.EqualFold(origin.Hostname(), target.Hostname()) ||
		port(origin.Port()) != port(target.Port()) || target.User != nil {
		return errors.New("DoH redirect to another server refused")
	}
	return nil
}
