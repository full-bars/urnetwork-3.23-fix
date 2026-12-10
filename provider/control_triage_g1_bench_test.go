package main

import (
	"fmt"
	"os"
	"testing"
)

// L38, L59, G86: cost of the receipt lookup alone for N kept landed claims.
func BenchmarkTriageG1ClaimAppliedLookups(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			applied := &controlAppliedClaims{HighWater: uint64(n)}
			claims := make([]controlClaimFile, n)
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("%032x", i+1)
				applied.Receipts = append(applied.Receipts, controlClaimReceipt{Seq: uint64(i + 1), ID: id})
				claims[i] = controlClaimFile{Seq: uint64(i + 1), ID: id}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, c := range claims {
					_, _ = claimApplied(c, applied)
				}
			}
		})
	}
}

// The same drain also reads every kept file. This is the cost the receipt
// lookup is compared against.
func BenchmarkTriageG1PlanReadsKeptClaims(b *testing.B) {
	const n = 10000
	dir := b.TempDir()
	applied := &controlAppliedClaims{HighWater: n}
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("%032x", i)
		if err := os.WriteFile(controlClaimPath(dir, uint64(i), id), []byte(`[{"op":"set","key":"proxy_url_max","value":"x"}]`), 0o600); err != nil {
			b.Fatal(err)
		}
		applied.Receipts = append(applied.Receipts, controlClaimReceipt{Seq: uint64(i), ID: id})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		planControlOverlay(dir, applied)
	}
}
