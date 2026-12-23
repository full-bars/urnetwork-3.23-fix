package connect

import "testing"

func TestForgetProxySourceDropsTheLabel(t *testing.T) {
	const key = "10.3.0.1:1080"
	SetProxySource(key, "url")
	if v, _ := proxySourceLabels.Load(key); v != "url" {
		t.Fatalf("label = %v, want url", v)
	}
	ForgetProxySource(key)
	if v, ok := proxySourceLabels.Load(key); ok {
		t.Fatalf("label %v stayed after the proxy was forgotten", v)
	}
}
