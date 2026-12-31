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
	// or how many sign-ins in a row may fail, for a node that never starts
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
	onlineProxies int
	recoveryOn    bool
	mirrorsSet    bool
}

func currentOfflineFacts() offlineFacts {
	mirrors, _ := globalControlState.get(extenderSeedMirrorsControlKey)
	parsed, _ := parseExtenderSeedMirrors(mirrors)
	return offlineFacts{
		regionSet:     connect.IngressCountryCode() != "",
		onlineProxies: len(connect.ProxyPoolSnapshotExcluding(trimHeldSnapshot()).Online),
		recoveryOn:    globalConnectionRecovery.Enabled(),
		mirrorsSet:    0 < len(parsed),
	}
}

type offlineNotice struct {
	mu                       sync.Mutex
	downSince                time.Time
	signIns                  int
	shown                    bool
	authenticated, dnsFailed bool

	now   func() time.Time
	facts func() offlineFacts
	// whether the operator wants a direct slot at all
	direct func() bool
	log    func(string, ...any)
}

var globalOfflineNotice = &offlineNotice{now: time.Now, facts: currentOfflineFacts, direct: isDirectEnabled, log: tlog}

// failedAttempt counts consecutive direct sign-in failures, including fast refusals.
func (n *offlineNotice) failedAttempt(dnsFailed bool) {
	n.mu.Lock()
	n.dnsFailed = dnsFailed
	n.authenticated = false
	n.signIns += 1
	n.mu.Unlock()
	n.observe(false)
}

// signedIn notes that the api answered a direct sign-in.
func (n *offlineNotice) signedIn() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.authenticated, n.dnsFailed = true, false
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
	n.log("📴 [net] The direct connection is offline. %s\n", report.Problem)
	for i, step := range report.Steps {
		n.log("📴 [net] Try %d: %s\n", i+1, step.Do)
		n.log("📴 [net]        What it reveals: %s\n", step.Reveals)
	}
}

// report is nil unless the notice is up. It follows the settings in force, so a
// step disappears once it is taken.
func (n *offlineNotice) report() *OfflineReport {
	n.mu.Lock()
	shown, since, signedIn, dnsFailed := n.shown, n.downSince, n.authenticated, n.dnsFailed
	n.mu.Unlock()
	if !shown || !n.direct() {
		return nil
	}
	facts := n.facts()
	report := &OfflineReport{Since: since}
	add := func(do, reveals string) { report.Steps = append(report.Steps, OfflineStep{Do: do, Reveals: reveals}) }
	if signedIn {
		report.Problem = "Sign-in worked. The direct connection that carries traffic is down. A sign-in relay cannot fix this."
		add("Check firewall rules or try another network you trust.", "That network can see the platform address and may see its name.")
	} else {
		report.Problem = "Sign-in to the platform failed."
		if facts.regionSet && dnsFailed {
			report.Problem = "We couldn't get a usable platform address over encrypted DNS."
		}
		add("Check your internet connection and system clock first.", "Checking local settings sends nothing to a relay.")
		if !facts.regionSet {
			add(fmt.Sprintf("Try urnet-tools set connection-region <code> if you connect from %s.", strings.Join(connect.IngressCountryCodes(), ", ")), "Encrypted DNS services see your public address and the names you ask for.")
		}
		if !facts.regionSet || dnsFailed {
			add("Try urnet-tools set dns-servers https://<ip>/dns-query with an encrypted DNS service you trust.", "That service sees your public address and the names you ask for. Built-in services may also be asked. Turning the region off can expose those names to your network.")
		}
		if !facts.recoveryOn {
			add("If you trust a relay, urnet-tools set connection-recovery on lets it carry sign-in and API requests.", "It sees your public address and the platform. HTTPS protects your login. Your network can still see direct attempts and the relay.")
		}
		if !facts.mirrorsSet {
			add("A relay needs a saved address or a trusted list. To use a list, run urnet-tools set extender-seed-mirrors <url>.", "The list service sees your address and the request, even with recovery off.")
		}
	}
	if facts.onlineProxies > 0 {
		report.Problem += fmt.Sprintf(" Online proxy slots: %d.", facts.onlineProxies)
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
			n.authenticated, n.dnsFailed = false, false
			n.mu.Unlock()
			return
		case <-ticker.C:
		}
	}
}
