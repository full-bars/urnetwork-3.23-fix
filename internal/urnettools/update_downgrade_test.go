package urnettools

import (
	"strings"
	"testing"
	"time"
)

func TestIsDowngrade(t *testing.T) {
	cases := []struct {
		installed, target string
		want              bool
	}{
		{"v3.23.0-fix.36.0", "v3.23.0-fix.35.1", true},
		{"3.23.0-fix.36.0", "v3.23.0-fix.35.1", true},
		{"v3.23.0-fix.36.0", "v3.23.0-fix.36.0", false},
		{"v3.23.0-fix.35.1", "v3.23.0-fix.36.0", false},
		{"v3.23.0-fix.36.0-rc10", "v3.23.0-fix.36.0-rc9", true},
		{"v3.23.0-fix.36.0-rc9", "v3.23.0-fix.36.0-rc10", false},
		// a release candidate moves on to its final release
		{"v3.23.0-fix.36.0-rc1", "v3.23.0-fix.36.0", false},
		{"v3.23.0-fix.36.0-rc1", "v3.23.0-fix.35.1", true},
		// a calendar version is another numbering, so it cannot be ordered
		{"v2026.11.20-1103478850", "v3.23.0-fix.36.0", false},
		{"v2026.11.20-2", "v2026.11.14-1", true},
		{"dev", "v3.23.0-fix.36.0", false},
		{"", "v3.23.0-fix.36.0", false},
	}
	for _, c := range cases {
		if got := isDowngrade(c.installed, c.target); got != c.want {
			t.Errorf("isDowngrade(%q, %q) = %v, want %v", c.installed, c.target, got, c.want)
		}
	}
}

func offerRelease(t *testing.T, tag string) {
	t.Helper()
	asset, err := runningToolAssetName()
	if err != nil {
		t.Fatal(err)
	}
	info, at := cachedLatest, cachedLatestTime
	t.Cleanup(func() { cachedLatest, cachedLatestTime = info, at })
	cachedLatest = &releaseInfo{
		Tag:            tag,
		ProviderDigest: strings.Repeat("a", 64),
		Assets:         []releaseAsset{{Name: asset, Digest: "sha256:" + strings.Repeat("b", 64)}},
	}
	cachedLatestTime = time.Now()
}

func TestSelfUpdateDoesNotGoBackByItself(t *testing.T) {
	offerRelease(t, "v3.23.0-fix.35.1")
	old := ToolVersion
	ToolVersion = "v3.23.0-fix.36.0"
	t.Cleanup(func() { ToolVersion = old })

	out := captureStdout(t, func() {
		if err := cmdSelfUpdate(nil, false, true); err != nil {
			t.Error(err)
		}
	})
	if strings.Contains(out, "would update") || !strings.Contains(out, "--tag v3.23.0-fix.35.1") {
		t.Fatalf("automatic self-update to an older release:\n%s", out)
	}
	// an explicit --tag still goes back
	out = captureStdout(t, func() {
		if err := cmdSelfUpdate([]string{"--tag", "v3.23.0-fix.35.1", "--digest", strings.Repeat("a", 64)}, false, true); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "would update") {
		t.Fatalf("an explicit --tag did not go back:\n%s", out)
	}
}

func TestUpdateDoesNotGoBackByItself(t *testing.T) {
	offerRelease(t, "v3.23.0-fix.35.1")
	discover := updateDiscoverFn
	updateDiscoverFn = func() []Provider {
		return []Provider{{Unit: "urnetwork.service", Binary: t.TempDir() + "/provider", Version: "v3.23.0-fix.36.0"}}
	}
	t.Cleanup(func() { updateDiscoverFn = discover })

	out := captureStdout(t, func() {
		if err := cmdUpdate([]string{"--all"}, false, true); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "newer than") || !strings.Contains(out, "--tag v3.23.0-fix.35.1") {
		t.Fatalf("automatic update to an older release was not reported:\n%s", out)
	}
}

// The re-executed tool gets --tag from its parent. It goes back a version only
// when the operator was the one who named the tag.
func TestReexecKeepsWhoChoseTheTag(t *testing.T) {
	chosen := []Provider{{Unit: "urnetwork.service", Binary: t.TempDir() + "/provider", Version: "v3.23.0-fix.36.0"}}
	discover := updateDiscoverFn
	updateDiscoverFn = func() []Provider { return chosen }
	t.Cleanup(func() { updateDiscoverFn = discover })
	t.Setenv(urnetUpdateReexecEnv, "1")
	t.Setenv(urnetUpdatePinnedEnv, encodeReexecSelection(chosen))
	args := []string{"--tag", "v3.23.0-fix.35.1", "--digest", strings.Repeat("a", 64), "--unit", "urnetwork.service"}

	for _, auto := range []string{"1", ""} {
		t.Setenv(urnetUpdateAutoTagEnv, auto)
		out := captureStdout(t, func() {
			if err := cmdUpdate(args, false, true); err != nil {
				t.Error(err)
			}
		})
		if got := strings.Contains(out, "newer than"); got != (auto == "1") {
			t.Fatalf("auto=%q refused=%v:\n%s", auto, got, out)
		}
	}
	for _, entry := range reexecEnvironment([]string{urnetUpdateAutoTagEnv + "=1"}, chosen) {
		if strings.HasPrefix(entry, urnetUpdateAutoTagEnv+"=") {
			t.Fatal("a stale auto-tag mark was passed on")
		}
	}
}
