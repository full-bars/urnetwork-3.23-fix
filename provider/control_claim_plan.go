package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const controlClaimPrefix = "pending_overrides.claimed."

type controlClaimFile struct {
	Path string
	Seq  uint64
	ID   string
}

// listControlClaims orders claims by their durable sequence, never by their
// random IDs. A malformed name is an error rather than an invisible batch.
func listControlClaims(dir string) ([]controlClaimFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var claims []controlClaimFile
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), controlClaimPrefix) {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(entry.Name(), controlClaimPrefix), ".")
		if len(parts) != 2 || len(parts[0]) != 20 || len(parts[1]) != 32 {
			return nil, fmt.Errorf("invalid claimed queue name %q", entry.Name())
		}
		seq, err := strconv.ParseUint(parts[0], 10, 64)
		if err != nil || seq == 0 || fmt.Sprintf("%020d", seq) != parts[0] {
			return nil, fmt.Errorf("invalid claimed queue sequence in %q", entry.Name())
		}
		for _, c := range parts[1] {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return nil, fmt.Errorf("invalid claimed queue ID in %q", entry.Name())
			}
		}
		claims = append(claims, controlClaimFile{Path: filepath.Join(dir, entry.Name()), Seq: seq, ID: parts[1]})
	}
	sort.Slice(claims, func(i, j int) bool { return claims[i].Seq < claims[j].Seq })
	for i := 1; i < len(claims); i++ {
		if claims[i-1].Seq == claims[i].Seq {
			return nil, fmt.Errorf("duplicate claimed queue sequence %d", claims[i].Seq)
		}
	}
	return claims, nil
}

// claimApplied requires the matching ID even below the high-water mark. A
// surviving file without a matching receipt must never be silently replayed.
func claimApplied(claim controlClaimFile, applied *controlAppliedClaims) (bool, error) {
	if applied == nil {
		return false, nil
	}
	for _, receipt := range applied.Receipts {
		if receipt.Seq == claim.Seq && receipt.ID == claim.ID {
			if claim.Seq > applied.HighWater {
				return false, fmt.Errorf("claim %s is above receipt high-water mark", claim.Path)
			}
			return true, nil
		}
	}
	if claim.Seq <= applied.HighWater {
		return false, fmt.Errorf("claim %s has no matching receipt", claim.Path)
	}
	return false, nil
}
