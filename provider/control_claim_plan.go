package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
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

// claimControlQueue is called with the queue lock held. It only claims after
// every older file has been finalized; callers must drain those files first.
// Rename preserves the original queue's owner and mode.
func claimControlQueue(queuePath string, applied *controlAppliedClaims) (*controlClaimFile, error) {
	dir := filepath.Dir(queuePath)
	claims, err := listControlClaims(dir)
	if err != nil {
		return nil, err
	}
	if len(claims) != 0 {
		return nil, fmt.Errorf("older claimed queue files remain in %s", dir)
	}
	var seq uint64
	if applied != nil {
		seq = applied.HighWater
		for _, receipt := range applied.Receipts {
			if receipt.Seq > seq {
				seq = receipt.Seq
			}
		}
	}
	if seq == math.MaxUint64 {
		return nil, fmt.Errorf("claimed queue sequence exhausted in %s", dir)
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	claim := &controlClaimFile{Seq: seq + 1, ID: hex.EncodeToString(id[:])}
	claim.Path = filepath.Join(dir, fmt.Sprintf("%s%020d.%s", controlClaimPrefix, claim.Seq, claim.ID))
	if err := os.Rename(queuePath, claim.Path); err != nil {
		return nil, err
	}
	if err := syncControlClaimDir(dir); err != nil {
		// The rename has happened even if durability could not be confirmed.
		// Return the claim so the caller can leave it in place for recovery.
		return claim, err
	}
	return claim, nil
}

func syncControlClaimDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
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
