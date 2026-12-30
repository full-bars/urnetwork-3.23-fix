package urnettools

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Saved rows are inventory. Running and up count only what the running
// provider confirms.
func TestProxyDoctorSeparatesSavedFromRunning(t *testing.T) {
	stateDir := t.TempDir()
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version": 2,
		"proxies": map[string]any{
			"192.0.2.1:1080": map[string]any{"id": 1, "health": "up"},
			"192.0.2.2:1080": map[string]any{"id": 2, "health": "up"},
			"192.0.2.3:1080": map[string]any{"id": 3, "last_launch_error": "held by trim cap 2"},
		},
	})
	previous := doctorLiveCellsFn
	t.Cleanup(func() { doctorLiveCellsFn = previous })
	report := func(running *bool, cells map[int]ProxyCellDetail, err error) *ProxyDoctorReport {
		t.Helper()
		doctorLiveCellsFn = func(Provider) (map[int]ProxyCellDetail, error) { return cells, err }
		target := doctorTargetInfo{stateDir: stateDir}
		if running != nil {
			target.provider = &Provider{StateDir: stateDir, Running: *running}
		}
		r, buildErr := buildProxyDoctorReport(target, time.Unix(0, 0))
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		return r
	}
	yes, no := true, false

	r := report(&no, nil, nil)
	if r.RunningCount != 0 || r.UpCount != 0 || r.SavedCount != 2 {
		t.Errorf("stopped: running %d up %d saved %d, want 0/0/2", r.RunningCount, r.UpCount, r.SavedCount)
	}

	// proxy 2 was removed, and the trim capped one has a parked cell
	r = report(&yes, map[int]ProxyCellDetail{
		1: {Index: 1, State: connect.ProxyCellUp},
		3: {Index: 3, State: connect.ProxyCellParked},
	}, nil)
	if r.RunningCount != 1 || r.UpCount != 1 || r.NotUpCount != 0 || r.SavedCount != 2 {
		t.Errorf("live: running %d up %d not up %d saved %d, want 1/1/0/2", r.RunningCount, r.UpCount, r.NotUpCount, r.SavedCount)
	}

	// no discovered provider, and a socket that rejects the question
	r = report(nil, nil, errors.New("unknown command"))
	if r.CountsNote == "" {
		t.Error("unverified counts have no note")
	}
}
