package urnettools

import (
	"encoding/json"
	"fmt"
	"path/filepath"
)

// maxRejectedFileBytes caps the read of the provider's archive. The provider
// bounds its entries well inside this.
const maxRejectedFileBytes = 4 << 20

// maxProviderStateReadBytes caps the read of provider_state.json for the same reason.
const maxProviderStateReadBytes = 32 << 20

// rejectedPendingOverridesFile is where the provider keeps the queued
// overrides it refused at startup, beside pending_overrides.json. It is a
// plain JSON array a person can read: op, key, value, reason, and when.
const rejectedPendingOverridesFile = "pending_overrides.rejected.json"

// rejectedPendingOverrideEntry mirrors the provider's own record.
type rejectedPendingOverrideEntry struct {
	Op     string `json:"op"`
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

// readRejectedPendingOverrides reads the provider's record of queued overrides
// it refused. It takes no lock and writes nothing: the provider replaces the
// file with a rename, so a reader sees either the old or the new list.
func readRejectedPendingOverrides(p Provider) []rejectedPendingOverrideEntry {
	if p.StateDir == "" {
		return nil
	}
	// Use the same pinned state-directory handle as other state reads. This
	// refuses a swapped state directory and symlink/FIFO archive entries.
	h, err := openProviderStateDir(p)
	if err != nil {
		return nil
	}
	defer h.Close()
	data, err := h.readFile(rejectedPendingOverridesFile, maxRejectedFileBytes)
	if err != nil || len(data) == 0 {
		return nil
	}
	var entries []rejectedPendingOverrideEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil
	}
	return entries
}

// printRejectedOverridesWarning prints one line when the provider refused a
// queued override at startup. The operator queued it and was told the queue
// accepted it, so the reason has to be visible without hunting for the file.
func printRejectedOverridesWarning(p Provider) {
	entries := readRejectedPendingOverrides(p)
	if len(entries) == 0 {
		return
	}
	plural := "s"
	if len(entries) == 1 {
		plural = ""
	}
	fmt.Printf("⚠ %d queued override%s rejected at startup; see %s\n",
		len(entries), plural, sanitizeTerminalText(filepath.Join(p.StateDir, rejectedPendingOverridesFile), 0))
	const show = 3
	for i, e := range entries {
		if i == show {
			fmt.Printf("  ... and %d more\n", len(entries)-show)
			break
		}
		key := sanitizeSummary(e.Key)
		if key == "" {
			key = "(no key)"
		}
		fmt.Printf("  %s %s: %s\n", sanitizeSummary(e.Op), key, sanitizeSummary(e.Reason))
	}
}
