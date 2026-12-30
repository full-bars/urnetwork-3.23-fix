package urnettools

// Why the platform holds clients at the client limit, as the provider learned
// it (provider/held_why.go). status and top read the counts from the control
// socket snapshot, and `proxy doctor` and `proxy health` read the list from
// held_why.json.

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	heldWhyFileName = "held_why.json"
	// the provider rewrites the file every minute while clients are held
	heldWhyFileMaxAge = 5 * time.Minute
)

// SnapshotHeldWhy is the held clients per cause. The counts are the proxies.
// Direct is the cause of a held direct connection.
type SnapshotHeldWhy struct {
	NetworkChecks int    `json:"network_checks,omitempty"`
	Reliability   int    `json:"reliability,omitempty"`
	Unknown       int    `json:"unknown,omitempty"`
	Direct        string `json:"direct,omitempty"`
}

// heldWhyCounts is "13 network checks, 1 reliability, direct: network checks".
// It is empty when there is nothing to say.
func heldWhyCounts(w *SnapshotHeldWhy) string {
	if w == nil {
		return ""
	}
	var parts []string
	add := func(n int, label string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, label))
		}
	}
	add(w.NetworkChecks, "network checks")
	add(w.Reliability, "reliability")
	add(w.Unknown, "unknown")
	switch w.Direct {
	case "":
	case "network_checks":
		parts = append(parts, "direct: network checks")
	case "reliability":
		parts = append(parts, "direct: reliability")
	default:
		parts = append(parts, "direct: unknown")
	}
	return strings.Join(parts, ", ")
}

// ProxyDoctorHeld is one client the client limit holds.
type ProxyDoctorHeld struct {
	// rawProxy is the unmasked host:port from held_why.json, kept for the
	// held-proxy tests. It is never printed or marshaled.
	rawProxy      string
	Proxy         string `json:"proxy"`
	ProxyID       int    `json:"proxy_id,omitempty"`
	Cause         string `json:"cause"`
	CheckStatus   string `json:"check_status,omitempty"`
	Reason        string `json:"reason,omitempty"`
	NextTrialTime string `json:"next_trial_time,omitempty"`
	CheckedAt     string `json:"checked_at,omitempty"`
}

// readHeldClients returns the held clients the running provider saved. A
// missing, unreadable or left over file is no held clients. The file belongs
// to the provider user, so only known words and clean addresses are kept.
func readHeldClients(stateDir string, now time.Time) []ProxyDoctorHeld {
	b, err := readStateFileNoFollow(stateDir, heldWhyFileName)
	if err != nil {
		return nil
	}
	var file struct {
		Updated string            `json:"updated"`
		Clients []ProxyDoctorHeld `json:"clients"`
	}
	if json.Unmarshal(b, &file) != nil {
		return nil
	}
	updated, err := time.Parse(time.RFC3339, file.Updated)
	if err != nil || now.Sub(updated) > heldWhyFileMaxAge {
		return nil
	}
	for i := range file.Clients {
		c := &file.Clients[i]
		c.rawProxy = c.Proxy
		if c.Proxy != "direct" {
			c.Proxy = doctorMaskedAddress(c.Proxy)
		}
		switch c.Cause {
		case "network_checks", "reliability":
		default:
			c.Cause = "unknown"
		}
		switch c.CheckStatus {
		case "running", "passed", "failed":
		default:
			c.CheckStatus = ""
		}
		if len(c.Reason) > 40 || strings.Trim(c.Reason, "abcdefghijklmnopqrstuvwxyz_") != "" {
			c.Reason = ""
		}
		c.NextTrialTime = heldWhyTime(c.NextTrialTime)
		c.CheckedAt = heldWhyTime(c.CheckedAt)
	}
	return file.Clients
}

func heldWhyTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// heldWhyLine says in plain words why one client is held.
func heldWhyLine(c ProxyDoctorHeld) string {
	if c.CheckedAt == "" {
		return "no recent answer from the platform"
	}
	if c.Reason != "" && c.Reason != "client_limit" {
		return "the platform does not report a client limit hold (reason: " + c.Reason + ")"
	}
	why := "the platform gave no cause"
	switch {
	case c.Cause == "network_checks":
		why = "failed its network checks"
	case c.Cause == "reliability":
		why = "its connection was not steady enough (reliability)"
	case c.CheckStatus == "running":
		return "network check running"
	case c.CheckStatus == "passed":
		return "check passed, waiting for the hold to end"
	}
	if c.CheckStatus != "" {
		why += ", check " + c.CheckStatus
	}
	if c.NextTrialTime != "" {
		why += ", next check from " + c.NextTrialTime
	}
	return why
}

// writeHeldClients prints the held clients. max 0 prints all of them.
func writeHeldClients(out io.Writer, held []ProxyDoctorHeld, max int) {
	if len(held) == 0 {
		return
	}
	fmt.Fprintf(out, "Held by the client limit (%d):\n", len(held))
	for i, c := range held {
		if max > 0 && i == max {
			fmt.Fprintf(out, "  ... and %d more ('urnet-tools proxy doctor --json' lists all)\n", len(held)-i)
			break
		}
		name := c.Proxy
		if name != "direct" && c.ProxyID > 0 {
			name = fmt.Sprintf("proxy[%d] %s", c.ProxyID, name)
		}
		fmt.Fprintf(out, "  %s  %s\n", name, heldWhyLine(c))
	}
	fmt.Fprintln(out, "  They have no free place in your account's client limit. They try again on their own.")
}
