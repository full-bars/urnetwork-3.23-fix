package urnettools

import (
	"testing"

	"github.com/urnetwork/connect"
)

func TestApplyDoctorLiveHealth(t *testing.T) {
	saved := func() *doctorProxyState {
		return &doctorProxyState{Proxies: map[string]doctorProxyEntry{
			"a:1":    {ID: 1, Health: "up"},
			"b:1":    {ID: 2, Health: "up"},
			"c:1":    {ID: 3, Health: "degraded"},
			"direct": {ID: 0, Health: "up"},
		}}
	}
	check := func(name string, state *doctorProxyState, want map[string]string) {
		t.Helper()
		for key, health := range want {
			if got := state.Proxies[key].Health; got != health {
				t.Errorf("%s: %s = %q, want %q", name, key, got, health)
			}
		}
	}

	// proxy 1 is connecting again after a restart, proxy 2 was evicted and
	// proxy 3 came back since the last heartbeat
	state := saved()
	applyDoctorLiveHealth(state, map[int]ProxyCellDetail{
		1: {Index: 1, State: connect.ProxyCellConnecting},
		3: {Index: 3, State: connect.ProxyCellUp},
	}, false)
	check("live", state, map[string]string{"a:1": "connecting", "b:1": "not running", "c:1": "up", "direct": "up"})

	state = saved()
	applyDoctorLiveHealth(state, nil, true)
	check("stopped", state, map[string]string{"a:1": "stopped", "b:1": "stopped", "c:1": "degraded"})

	state = saved()
	applyDoctorLiveHealth(state, nil, false)
	check("silent", state, map[string]string{"a:1": "up", "b:1": "up", "c:1": "degraded"})
}
