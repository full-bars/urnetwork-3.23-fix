package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// The connection_region key is the country the operator says this machine
// connects from (`urnet-tools set connection-region <code>`). It is stored only
// on this machine and is never sent. With a region, the platform's names are
// looked up over DNS over HTTPS, the region's servers first. It does not hide
// the provider: the local network still sees the platform's address, and the
// name in the TLS handshake unless ECH is used.
const connectionRegionKey = "connection_region"

func connectionRegionValue(state *controlState) string {
	if v, ok := state.get(connectionRegionKey); ok {
		if code, err := connect.ParseIngressCountryCode(v); err == nil && code != "" {
			return code
		}
	}
	return "off"
}

// The log does not name the country: the log goes into diag bundles.
func applyConnectionRegion(value string) error {
	previous := connect.IngressCountryCode()
	if err := connect.SetIngressCountryCode(value); err != nil {
		return err
	}
	switch current := connect.IngressCountryCode(); {
	case current != "":
		tlog("⚙️ [control] applied connection_region: set. Platform names now use DNS over HTTPS. This does not hide the provider.\n")
	case previous != "":
		tlog("⚙️ [control] applied connection_region: off\n")
	}
	return nil
}

const (
	// how long the direct slot may have no platform connection before the
	// setting is suggested
	connectionRegionSuggestAfter = 5 * time.Minute
	connectionRegionSuggestEvery = 6 * time.Hour
	connectionRegionCheckEvery   = 30 * time.Second
)

// connectionRegionSuggestion logs one line that suggests the setting when this
// host cannot reach the platform directly and no region is picked.
type connectionRegionSuggestion struct {
	mu        sync.Mutex
	downSince time.Time
	lastLog   time.Time
	now       func() time.Time
	log       func(string, ...any)
}

var globalConnectionRegionSuggestion = &connectionRegionSuggestion{now: time.Now, log: tlog}

// suggest logs the line now, at most once in connectionRegionSuggestEvery.
func (s *connectionRegionSuggestion) suggest() {
	if connect.IngressCountryCode() != "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.lastLog.IsZero() && now.Sub(s.lastLog) < connectionRegionSuggestEvery {
		return
	}
	s.lastLog = now
	s.log("💡 [net] cannot reach the platform. If this machine is in one of these countries (%s), try: urnet-tools set connection-region <code>. It does not hide the provider.\n",
		strings.Join(connect.IngressCountryCodes(), ", "))
}

// observe takes one look at the direct slot's platform connection.
func (s *connectionRegionSuggestion) observe(connected bool) {
	s.mu.Lock()
	now := s.now()
	if connected {
		s.downSince = time.Time{}
	} else if s.downSince.IsZero() {
		s.downSince = now
	}
	due := !s.downSince.IsZero() && connectionRegionSuggestAfter <= now.Sub(s.downSince)
	s.mu.Unlock()
	if due {
		s.suggest()
	}
}

// watch observes connected until ctx ends.
func (s *connectionRegionSuggestion) watch(ctx context.Context, connected func() bool) {
	ticker := time.NewTicker(connectionRegionCheckEvery)
	defer ticker.Stop()
	for {
		s.observe(connected())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
