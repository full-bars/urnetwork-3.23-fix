package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetricsGradeDistribution(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".urnetwork")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	state := `{"proxies":{"a":{"graded":true,"score":0.95},"b":{"graded":true,"score":0.85},"c":{"graded":true,"score":0.75},"d":{"graded":true,"score":0.65},"f":{"graded":true,"score":0},"pending":{"graded":true,"score":0.95,"pending":true},"ungraded":{}}}`
	url := `{"cache":{"a":{"graded":true,"score":0.95},"f":{"graded":true,"score":0},"ungraded":{}}}`
	for name, contents := range map[string]string{"proxy.state": state, "proxy_url.json": url} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out := providerExtraMetrics()
	for _, tier := range []string{"A", "B", "C", "D", "F", "pending", "ungraded"} {
		want := `urnet_proxy_grades{tier="` + tier + `"} 1` + "\n"
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, sample := range []string{`urnet_url_proxy_grades{tier="A"} 1`, `urnet_url_proxy_grades{tier="F"} 1`, `urnet_url_proxy_ungraded 1`} {
		if !strings.Contains(out, sample+"\n") {
			t.Errorf("missing %q", sample)
		}
	}
	if strings.Contains(out, `tier="E"`) {
		t.Error("nonexistent E tier exported")
	}
}
