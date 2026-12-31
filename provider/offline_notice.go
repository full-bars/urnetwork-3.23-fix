package main

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	// recovery is on and there is no relay for it to use
	noRelays bool
}

func currentOfflineFacts() offlineFacts {
	mirrors, _ := globalControlState.get(extenderSeedMirrorsControlKey)
	parsed, _ := parseExtenderSeedMirrors(mirrors)
	relays, relaysKnown := knownRelays()
	return offlineFacts{
		regionSet:     connect.IngressCountryCode() != "",
		onlineProxies: len(connect.ProxyPoolSnapshotExcluding(trimHeldSnapshot()).Online),
		recoveryOn:    globalConnectionRecovery.Enabled(),
		mirrorsSet:    0 < len(parsed),
		noRelays:      relaysKnown && relays == 0,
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
	if signedIn {
		report.Problem = "Sign-in worked, but the connection that carries traffic is down. The platform may be restarting. A sign-in relay cannot fix this."
		report.Steps = []OfflineStep{{
			Do:      "Wait a few minutes first. If it stays down, check your firewall rules or try another network you trust.",
			Reveals: "Waiting reveals nothing new. Another network can see the platform address and may see its name.",
		}}
	} else {
		report.Problem, report.Steps = signInSteps(facts, dnsFailed)
	}
	if facts.onlineProxies > 0 {
		report.Problem += fmt.Sprintf(" Online proxy slots: %d.", facts.onlineProxies)
	}
	return report
}

// signInSteps is what to try when the platform cannot be reached to sign in.
// The free steps come first, because the platform itself may be down.
func signInSteps(facts offlineFacts, dnsFailed bool) (problem string, steps []OfflineStep) {
	add := func(do, reveals string) { steps = append(steps, OfflineStep{Do: do, Reveals: reveals}) }
	problem = "Sign-in to the platform failed. The platform may be down, or your network may block it."
	if facts.regionSet && dnsFailed {
		problem = "We couldn't get a usable platform address over encrypted DNS."
	}
	add("Wait a few minutes first. Then check your internet connection, firewall and system clock.", "Nothing new.")
	if !facts.regionSet {
		add(fmt.Sprintf("Try urnet-tools set connection-region <code> if you connect from %s. It stops plain DNS for the platform names, so this node stays offline if your network blocks encrypted DNS. Undo it with connection-region off.", strings.Join(connect.IngressCountryCodes(), ", ")),
			"Encrypted DNS services see your public address and the names you ask for.")
	}
	if !facts.regionSet || dnsFailed {
		add("Try urnet-tools set dns-servers https://<ip>/dns-query with an encrypted DNS service you trust.", "That service sees your public address and the names you ask for. Built-in services may also be asked.")
	}
	if facts.regionSet && dnsFailed {
		add("If your network blocks encrypted DNS, urnet-tools set connection-region off allows plain DNS again.", "Your network can then read the platform names you look up.")
	}
	if !facts.recoveryOn {
		add("If you trust a relay, urnet-tools set connection-recovery on lets it carry sign-in and API requests.", "It sees your public address and the platform. HTTPS protects your login. Your network can still see direct attempts and the relay.")
	}
	if !facts.mirrorsSet && (!facts.recoveryOn || facts.noRelays) {
		add("A relay needs a saved address or a trusted list. To use a list, run urnet-tools set extender-seed-mirrors <url>.", "The list service sees your address and the request, even with recovery off.")
	}
	return
}

// printAuthSteps tells the operator of a sign-in command what to try when the
// platform gave no answer. Such a command never uses a relay, so it says that
// in place of the recovery steps.
func printAuthSteps(out io.Writer, err error, dnsFailed bool) {
	var status *connect.HttpStatusError
	if err == nil || errors.As(err, &status) || errors.Is(err, context.Canceled) {
		return
	}
	facts := offlineFacts{regionSet: connect.IngressCountryCode() != "", recoveryOn: true}
	problem, steps := signInSteps(facts, dnsFailed)
	steps = append(steps, OfflineStep{
		Do:      "If the platform is blocked here, sign in from another network you trust. This command never uses a relay, even with connection-recovery on.",
		Reveals: "That network can see the platform address and may see its name.",
	})
	fmt.Fprintf(out, "%s\n", problem)
	for i, step := range steps {
		fmt.Fprintf(out, "Try %d: %s\n       What it reveals: %s\n", i+1, step.Do, step.Reveals)
	}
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
