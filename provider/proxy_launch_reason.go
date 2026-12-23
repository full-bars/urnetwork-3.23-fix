package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// proxyLaunchRecord is the last launch outcome recorded for one proxy
// identity: the reason the proxy did not come up, or "" after a launch that
// succeeded, and when that outcome happened.
type proxyLaunchRecord struct {
	lastError string
	at        time.Time
	// hold marks a capacity decision — a cap held the proxy back or shed it —
	// rather than an attempt's own failure. A later cancellation must not
	// replace it: the cancel is the consequence of the hold, and "held by trim
	// cap 33" is the answer the operator needs.
	hold bool
}

// proxyLaunchRecords holds the launch outcomes seen by THIS process, keyed by
// proxy identity (ProxySettings.Key()), so a launch failure can be recorded
// where it happens without a proxy.state read-modify-write per failure — a box
// with hundreds of dead proxies would otherwise rewrite the whole state file
// hundreds of times in a burst at every restart. The outcomes are copied onto
// the state entries by applyProxyLaunchReasons, which runs at the two places
// that already write proxy.state (the health snapshot and the reload), the same
// way applyLiveProxyHealth copies live health.
var proxyLaunchRecords = struct {
	sync.Mutex
	records map[string]proxyLaunchRecord
}{records: make(map[string]proxyLaunchRecord)}

// proxyLaunchReasonMaxLen bounds the stored sentence. proxy.state is read by
// operators and by the CLI status paths; a long error chain belongs in the
// ramlog, not in every entry of the snapshot file.
const proxyLaunchReasonMaxLen = 240

// sanitizeLaunchReason folds a reason onto one line and bounds its length, so
// the state file never carries an embedded newline or a megabyte of error text.
func sanitizeLaunchReason(reason string) string {
	reason = strings.Join(strings.Fields(reason), " ")
	if len(reason) <= proxyLaunchReasonMaxLen {
		return reason
	}
	reason = reason[:proxyLaunchReasonMaxLen]
	for 0 < len(reason) && !utf8.ValidString(reason) {
		reason = reason[:len(reason)-1]
	}
	return strings.TrimSpace(reason) + "…"
}

// recordProxyLaunchFailure stores why a proxy's launch did not produce a
// running proxy. The sentence is credential-redacted by the caller (see
// proxyLaunchFailureReason and trimCapSentence) and sanitized here, so no
// caller can put a password or a newline into proxy.state. An empty reason
// records nothing: "no reason" is not a useful verdict to show an operator.
func recordProxyLaunchFailure(key, reason string, now time.Time) {
	if key == "" {
		return
	}
	reason = sanitizeLaunchReason(reason)
	if reason == "" {
		return
	}
	storeProxyLaunchRecord(key, proxyLaunchRecord{lastError: reason, at: now})
}

// recordProxyLaunchCancelled records that the launch ended because its context
// was cancelled (a reload, a trim, a drain). It leaves a hold record in place:
// that is the decision the cancellation carries out, and it says more.
func recordProxyLaunchCancelled(key string, now time.Time) {
	if key == "" {
		return
	}
	proxyLaunchRecords.Lock()
	defer proxyLaunchRecords.Unlock()
	if record, ok := proxyLaunchRecords.records[key]; ok && record.hold {
		return
	}
	proxyLaunchRecords.records[key] = proxyLaunchRecord{
		lastError: "launch cancelled (reload, trim or drain)",
		at:        now,
	}
}

// recordProxyLaunchSuccess clears the stored reason: the proxy is running, so
// "why is it not running" has no answer any more. The timestamp is still
// recorded, so an operator can tell a proxy that launched a minute ago from one
// that has been up for a week.
func recordProxyLaunchSuccess(key string, now time.Time) {
	if key == "" {
		return
	}
	storeProxyLaunchRecord(key, proxyLaunchRecord{at: now})
}

func storeProxyLaunchRecord(key string, record proxyLaunchRecord) {
	proxyLaunchRecords.Lock()
	defer proxyLaunchRecords.Unlock()
	proxyLaunchRecords.records[key] = record
}

// recordProxyLaunchHold records why a desired proxy is deliberately not being
// launched, either held back by a capacity cap or shed from the running pool by
// one. The state entry is created when absent (resolveProxyID allocates the
// stable ID), because a proxy a cap has held since startup otherwise has no
// entry at all and the reason would never reach the operator.
func recordProxyLaunchHold(state *ProxyState, key, reason string, now time.Time) {
	if state == nil || key == "" {
		return
	}
	reason = sanitizeLaunchReason(reason)
	if reason == "" {
		return
	}
	resolveProxyID(state, key)
	proxyLaunchRecords.Lock()
	defer proxyLaunchRecords.Unlock()
	proxyLaunchRecords.records[key] = proxyLaunchRecord{lastError: reason, at: now, hold: true}
}

// applyProxyLaunchReasons copies the recorded outcomes onto the state entries
// and drops records for identities the state no longer lists: a proxy removed
// from its source has no entry to show a reason on, so keeping the record would
// only grow the map for the life of the process.
func applyProxyLaunchReasons(state *ProxyState) {
	if state == nil {
		return
	}
	proxyLaunchRecords.Lock()
	defer proxyLaunchRecords.Unlock()
	for key, record := range proxyLaunchRecords.records {
		entry, ok := state.Proxies[key]
		if !ok {
			delete(proxyLaunchRecords.records, key)
			continue
		}
		entry.LastLaunchError = record.lastError
		entry.LastLaunchAt = record.at.UTC().Format(time.RFC3339)
		state.Proxies[key] = entry
	}
}

// resetProxyLaunchReasons clears the in-process records. Tests only.
func resetProxyLaunchReasons() {
	proxyLaunchRecords.Lock()
	defer proxyLaunchRecords.Unlock()
	clear(proxyLaunchRecords.records)
}

// proxyLaunchFailureReason turns a failed launch into the short sentence saved
// as LastLaunchError. Credentials never reach the sentence: the error text goes
// through redactedErrorMessage, the helper the launch log lines already use.
func proxyLaunchFailureReason(err error) string {
	if errors.Is(err, errProxyURLBelowBar) {
		return "rejected by the stage-1 quality gate"
	}
	return "launch error: " + redactedErrorMessage(err)
}

// launchCancelled reports whether the launch ended because its context was
// cancelled (a reload, a trim, a drain) rather than by its own failure. The
// context decides as well as the error: a cancellation usually surfaces as the
// attempt's own error, not as context.Canceled.
func launchCancelled(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled))
}

// trimCapSentence is the sentence stored for a proxy a capacity cap keeps out
// of the running pool: held back before it launched, or shed from the pool.
// The automatic source is named when the cap came from the OOM or thrash guard
// rather than an operator command, because "raise the cap" means something
// different for each and the operator cannot act on the wrong one.
func trimCapSentence(verb string, cap int, source string) string {
	switch source {
	case trimCapOOM:
		return fmt.Sprintf("%s by the automatic OOM cap %d", verb, cap)
	case trimCapThrash:
		return fmt.Sprintf("%s by the automatic thrash cap %d", verb, cap)
	}
	return fmt.Sprintf("%s by trim cap %d", verb, cap)
}
