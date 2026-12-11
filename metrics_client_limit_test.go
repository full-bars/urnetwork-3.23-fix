package connect

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestClientLimitClosePrometheus(t *testing.T) {
	before := globalProm.clientLimitCloses.Load()
	var transport PlatformTransport
	transport.noteClientLimitClose(TransportMode(""), false, 0)
	w := httptest.NewRecorder()
	PrometheusHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{"# TYPE urnet_client_limit_closes_total counter", "urnet_client_limit_closes_total " + strconv.FormatInt(before+1, 10)} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("missing %q", want)
		}
	}
}
