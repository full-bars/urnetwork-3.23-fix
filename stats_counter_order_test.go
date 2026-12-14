package connect

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStatsCounterOrderings(t *testing.T) {
	// Insert the sample and its completion in every position of each
	// lifecycle. Catch-up uses the same file lock, so it follows completion.
	for _, lifecycle := range []string{"TART", "ATRT", "TATRT", "TAXRT", "XTART", "TARTX"} {
		for sample := 0; sample <= len(lifecycle); sample++ {
			for finish := sample; finish <= len(lifecycle); finish++ {
				for _, outcome := range []string{"success", "failure"} {
					steps := lifecycle[:sample] + "C[" + lifecycle[sample:finish] + "]C" + lifecycle[finish:]
					t.Run(steps+"/"+outcome, func(t *testing.T) {
						saveCounters(t)
						resetMetricsPersist(t)
						path := testStorePath(t)
						if err := RestoreMetricsCounters(path); err != nil {
							t.Fatal(err)
						}
						const index, a, b = 919301, "order-a", "order-b"
						key := a
						bw := registerTestProxyWithTraffic(t, index, key, 0, 0)
						var total metricsProxyCounters
						truth := map[string]metricsProxyCounters{}
						omittedAtSeed := map[string]metricsProxyCounters{}
						recovered := map[string]metricsProxyCounters{}
						add := metricsProxyCounters{TotalRx: 10, TotalTx: 7, BillableRx: 3, BillableTx: 4}
						run := func(ops string) {
							for _, op := range ops {
								switch op {
								case 'T':
									bw.TotalRx.Add(add.TotalRx)
									bw.TotalTx.Add(add.TotalTx)
									bw.BillableRx.Add(add.BillableRx)
									bw.BillableTx.Add(add.BillableTx)
									total = addProxyCounters(total, add)
									truth[key] = addProxyCounters(truth[key], add)
								case 'A', 'R':
									key = a
									if op == 'A' {
										key = b
									}
									RegisterProxy(index, key, key)
								case 'X':
									UnregisterProxy(index)
									bw = registerTestProxyWithTraffic(t, index, key, 0, 0)
									omittedAtSeed = map[string]metricsProxyCounters{a: truth[a], b: truth[b]}
									delete(omittedAtSeed, key)
									clear(recovered)
								case 'C':
									file, err := readMetricsCountersFile(path)
									if err != nil && !errors.Is(err, os.ErrNotExist) {
										t.Fatal(err)
									}
									omitted := omittedAtSeed[key]
									recovered[key] = subProxyCounters(omitted, subProxyCounters(omitted, file.Proxies[key]))
									if err := CatchUpMetricsCounters(); err != nil {
										t.Fatal(err)
									}
								}
							}
						}
						check := func() {
							t.Helper()
							file, err := readMetricsCountersFile(path)
							if err != nil && !errors.Is(err, os.ErrNotExist) {
								t.Fatal(err)
							}
							var got metricsProxyCounters
							for _, k := range []string{a, b} {
								got = addProxyCounters(got, addProxyCounters(file.Proxies[k], metricsProxyPending[k]))
							}
							live := metricsProxyCounters{TotalRx: bw.TotalRx.Load(), TotalTx: bw.TotalTx.Load(), BillableRx: bw.BillableRx.Load(), BillableTx: bw.BillableTx.Load()}
							got = addProxyCounters(got, subProxyCounters(live, bw.persistedBaseline))
							if got != total {
								t.Fatalf("durable + pending + live = %+v, want %+v", got, total)
							}
							missingA := subProxyCounters(omittedAtSeed[a], recovered[a])
							missingB := subProxyCounters(omittedAtSeed[b], recovered[b])
							held := subProxyCounters(total, addProxyCounters(missingA, missingB))
							if live != held {
								t.Fatalf("record = %+v, want %+v", live, held)
							}
						}
						before, afterSample, _ := strings.Cut(steps, "[")
						during, after, _ := strings.Cut(afterSample, "]")
						run(before)
						check()
						write := metricsPersistWrite
						injected := errors.New("injected write failure")
						metricsPersistWrite = func(path string, data []byte, mode os.FileMode) error {
							run(during)
							check()
							if outcome == "failure" {
								return injected
							}
							return write(path, data, mode)
						}
						err := FlushMetricsCounters()
						metricsPersistWrite = write
						if outcome == "failure" {
							if !errors.Is(err, injected) {
								t.Fatalf("flush = %v", err)
							}
						} else {
							if err != nil {
								t.Fatal(err)
							}
						}
						run(after)
						check()
						for range 2 {
							if err := FlushMetricsCounters(); err != nil {
								t.Fatal(err)
							}
							run("C")
							check()
						}
					})
				}
			}
		}
	}
}

func TestStatsPrunedPendingSurvivesRegistrationDuringWrite(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	const index, key = 919302, "returns-during-prune"
	registerTestProxyWithTraffic(t, index, key, 9, 3)
	UnregisterProxy(index)
	metricsProxyBase[key] = metricsProxyCounters{LastSeen: time.Now().Add(-2 * metricsProxyRetention).Unix()}

	var replacement *ProxyBandwidth
	write := metricsPersistWrite
	t.Cleanup(func() { metricsPersistWrite = write })
	metricsPersistWrite = func(path string, data []byte, mode os.FileMode) error {
		replacement = registerTestProxyWithTraffic(t, index, key, 2, 1)
		return write(path, data, mode)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	metricsPersistWrite = write
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := file.Proxies[key]; kept {
		t.Fatal("first write did not prune the retired identity")
	}
	wantPending := metricsProxyCounters{TotalRx: 9, BillableTx: 3}
	pending, credit := metricsProxyPending[key], replacement.persisted[key]
	credit.known.LastSeen = 0
	if pending != wantPending || credit.pending != wantPending || credit.known != (metricsProxyCounters{}) {
		t.Fatalf("pending = %+v, replacement credit = %+v, want pending %+v", pending, credit, wantPending)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err = readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := addProxyCounters(wantPending, metricsProxyCounters{TotalRx: 2, BillableTx: 1})
	got := file.Proxies[key]
	got.LastSeen = 0
	if got != want || replacement.TotalRx.Load() != want.TotalRx || replacement.BillableTx.Load() != want.BillableTx {
		t.Fatalf("stored = %+v, live rx = %d, live billable tx = %d, want %+v", got, replacement.TotalRx.Load(), replacement.BillableTx.Load(), want)
	}
}
