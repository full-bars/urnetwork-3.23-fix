package main

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// operator_feed.go keeps a short in-memory list of what an operator (or the
// automatic capacity logic) asked this provider to do. urnet-tools top reads it
// from the node snapshot it already polls, so a trim, a setting change or a
// shutdown shows in the Events panel without the viewer reading events.log.
//
// Entries carry no secrets. A setting's value is shown only when it is short and
// plain (on, off, a number), because some values are proxy URLs with credentials.

const (
	operatorFeedKeep     = 64 // entries held in memory
	operatorFeedSnapshot = 20 // newest entries a snapshot carries
	operatorTextMax      = 160
)

// OperatorAction is one entry of the feed. Seq grows by one per entry for the
// life of the process, so a reader that remembers the last Seq it saw asks for
// nothing twice.
type OperatorAction struct {
	Seq   uint64    `json:"seq"`
	At    time.Time `json:"at"`
	Level string    `json:"level"` // info or warn
	Text  string    `json:"text"`
}

type operatorFeedStore struct {
	mu    sync.Mutex
	seq   uint64
	items []OperatorAction
}

var operatorFeed = &operatorFeedStore{}

// recordOperatorAction appends one entry. Level is "info" or "warn".
func recordOperatorAction(level, format string, args ...any) {
	text := format
	if len(args) > 0 {
		text = fmt.Sprintf(format, args...)
	}
	operatorFeed.add(level, text, time.Now())
}

func (s *operatorFeedStore) add(level, text string, now time.Time) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	if len(text) > operatorTextMax {
		text = text[:operatorTextMax-3] + "..."
	}
	if level != "warn" {
		level = "info"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.items = append(s.items, OperatorAction{Seq: s.seq, At: now.UTC(), Level: level, Text: text})
	if len(s.items) > operatorFeedKeep {
		s.items = append([]OperatorAction(nil), s.items[len(s.items)-operatorFeedKeep:]...)
	}
}

// recent returns up to n newest entries, oldest first.
func (s *operatorFeedStore) recent(n int) []OperatorAction {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > len(s.items) {
		n = len(s.items)
	}
	if n <= 0 {
		return nil
	}
	return append([]OperatorAction(nil), s.items[len(s.items)-n:]...)
}

// operatorControlCmds are the control socket commands that change something. The
// read-only ones (snapshot, traffic, get, status and so on) are polled all day and
// would bury the entries that matter.
var operatorControlCmds = map[string]bool{
	"set":                    true,
	"clear":                  true,
	"shutdown":               true,
	"hotswap":                true,
	"reset_lifetime_traffic": true,
	"reset_unique_clients":   true,
	"proxy_scan":             true,
}

// plainOperatorToken reports whether s is short and made only of characters that
// cannot carry a URL, an address or a credential.
func plainOperatorToken(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

// describeControlAction renders a control request for the feed.
func describeControlAction(req controlRequest) string {
	key := req.Key
	if !plainOperatorToken(key, 48) {
		key = "?"
	}
	switch req.Cmd {
	case "set":
		if plainOperatorToken(req.Value, 24) {
			return fmt.Sprintf("set %s=%s", key, req.Value)
		}
		return fmt.Sprintf("set %s", key)
	case "clear":
		return fmt.Sprintf("clear %s", key)
	default:
		return req.Cmd
	}
}

// noteControlAction records a state-changing control request and how it ended.
func noteControlAction(req controlRequest, resp controlResponse) {
	if !operatorControlCmds[req.Cmd] {
		return
	}
	text := describeControlAction(req)
	if resp.OK {
		recordOperatorAction("info", "control: %s", text)
		return
	}
	reason := strings.TrimSpace(resp.Error)
	if req.Value != "" && !plainOperatorToken(req.Value, 24) {
		reason = "the value was refused"
	} else if reason == "" {
		reason = "refused"
	}
	recordOperatorAction("warn", "control: %s failed: %s", text, reason)
}
