package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// offline_notice.go tells the operator, in plain words, that this node cannot
// get online over its direct connection, what failed, and which settings to try
// next. Each step says what it reveals and to whom. The log gets it once for an
// outage. `urnet-tools status` and urtop show it until the connection is back.

const (
	// how long the direct slot may have no platform connection first
	offlineNoticeAfter = 5 * time.Minute
	// or how many sign-ins in a row may time out, for a node that never starts
	offlineNoticeSignIns    = 3
	offlineNoticeCheckEvery = 30 * time.Second
)

// OfflineReport is the notice in the snapshot.
type OfflineReport struct {
	Since   time.Time     `json:"since"`
	Problem string        `json:"problem"`
	Steps   []OfflineStep `json:"steps,omitempty"`
}

type OfflineStep struct {
	Do      string `json:"do"`
	Reveals string `json:"reveals"`
}

// offlineFacts is what the text depends on.
type offlineFacts struct {
	regionSet     bool
	lookupFailing bool
	recoveryOn    bool
	mirrorsSet    bool
}

func currentOfflineFacts() offlineFacts {
	mirrors, _ := globalControlState.get(extenderSeedMirrorsControlKey)
	parsed, _ := parseExtenderSeedMirrors(mirrors)
	return offlineFacts{
		regionSet:     connect.IngressCountryCode() != "",
		lookupFailing: connect.PlatformLookupFailing(),
		recoveryOn:    globalConnectionRecovery.Enabled(),
		mirrorsSet:    0 < len(parsed),
	}
}

type offlineNotice struct {
	mu        sync.Mutex
	downSince time.Time
	signIns   int
	shown     bool

	now   func() time.Time
	facts func() offlineFacts
	// whether the operator wants a direct slot at all
	direct func() bool
	log    func(string, ...any)
}

var globalOfflineNotice = &offlineNotice{now: time.Now, facts: currentOfflineFacts, direct: isDirectEnabled, log: tlog}

// signInFailed notes a direct sign-in that timed out.
func (n *offlineNotice) signInFailed() {
	n.mu.Lock()
	n.signIns += 1
	n.mu.Unlock()
	n.observe(false)
}

// signedIn notes that the api answered a direct sign-in.
func (n *offlineNotice) signedIn() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.signIns = 0
}

// observe takes one look at the direct slot's platform connection.
func (n *offlineNotice) observe(connected bool) {
	now := n.now()
	n.mu.Lock()
	if connected {
		wasShown := n.shown
		n.downSince, n.signIns, n.shown = time.Time{}, 0, false
		n.mu.Unlock()
		if wasShown {
			n.log("✅ [net] the direct connection to the platform is back.\n")
		}
		return
	}
	if n.downSince.IsZero() {
		n.downSince = now
	}
	due := !n.shown && (offlineNoticeAfter <= now.Sub(n.downSince) || offlineNoticeSignIns <= n.signIns)
	n.shown = n.shown || due
	n.mu.Unlock()
	if !due {
		return
	}
	report := n.report()
	if report == nil {
		return
	}
	n.log("📴 [net] This node cannot get online. %s\n", report.Problem)
	for i, step := range report.Steps {
		n.log("📴 [net] Try %d: %s\n", i+1, step.Do)
		n.log("📴 [net]        What it reveals: %s\n", step.Reveals)
	}
}

// report is nil unless the notice is up. It follows the settings in force, so a
// step disappears once it is taken.
func (n *offlineNotice) report() *OfflineReport {
	n.mu.Lock()
	shown, since, signIns := n.shown, n.downSince, n.signIns
	n.mu.Unlock()
	if !shown || !n.direct() {
		return nil
	}
	facts := n.facts()
	report := &OfflineReport{Since: since}
	switch {
	case facts.lookupFailing:
		report.Problem = "No encrypted DNS server answered, so the platform's address could not be looked up."
	case 0 < signIns:
		report.Problem = "Sign-in to the platform timed out."
	default:
		report.Problem = "The connection that carries traffic cannot be made, or it keeps closing."
	}
	add := func(do string, reveals string) {
		report.Steps = append(report.Steps, OfflineStep{Do: do, Reveals: reveals})
	}
	if !facts.regionSet {
		add(fmt.Sprintf("urnet-tools set connection-region <code>, if this machine is in one of these countries: %s", strings.Join(connect.IngressCountryCodes(), ", ")),
			"The encrypted DNS servers learn the platform's names. Your network still sees which addresses you contact.")
	}
	if !facts.regionSet || facts.lookupFailing {
		add("urnet-tools set dns-servers https://<ip>/dns-query, with an encrypted DNS server you trust",
			"That server learns the platform's names and your address.")
	}
	if !facts.recoveryOn {
		add("urnet-tools set connection-recovery on, to let sign-in and API requests use a relay. Traffic still needs the direct connection",
			"The relay learns your public address and that you contact the platform.")
	}
	if !facts.mirrorsSet {
		add("urnet-tools set extender-seed-mirrors <url>, with a relay list address you trust. It helps when no relay is known",
			"The server at that address learns that you asked for the relay list.")
	}
	return report
}

// watch observes connected until ctx ends.
func (n *offlineNotice) watch(ctx context.Context, connected func() bool) {
	ticker := time.NewTicker(offlineNoticeCheckEvery)
	defer ticker.Stop()
	for {
		n.observe(connected())
		select {
		case <-ctx.Done():
			// the direct slot stopped, so there is nothing to report on
			n.mu.Lock()
			n.downSince, n.signIns, n.shown = time.Time{}, 0, false
			n.mu.Unlock()
			return
		case <-ticker.C:
		}
	}
}
