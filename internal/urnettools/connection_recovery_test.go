package urnettools

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Turning recovery on, or setting a region, says what it reveals first. Turning
// a region off warns about plain DNS.
func TestConnectionNotices(t *testing.T) {
	for _, test := range []struct {
		key, value string
		want       []string
	}{
		{"connection-recovery", "on", []string{"A relay can see your public address", "does not hide your provider", "encrypted HTTPS"}},
		{"connection_recovery", "ON", []string{"A relay can see your public address"}},
		{"connection-recovery", "off", nil},
		{"connection-region", "ir", []string{"does not hide your provider", "encrypted DNS only", "direct slot"}},
		{"connection-region", "off", []string{"plain DNS"}},
		{"connection-region", "zz", nil},
		{"dns-backup", "on", nil},
	} {
		out := &strings.Builder{}
		printConnectionNotice(out, test.key, test.value)
		if (out.Len() == 0) != (len(test.want) == 0) {
			t.Errorf("%s %s: %q", test.key, test.value, out)
		}
		for _, want := range test.want {
			if !strings.Contains(strings.ReplaceAll(out.String(), "\n", " "), want) {
				t.Errorf("%s %s: no %q in %q", test.key, test.value, want, out)
			}
		}
	}
}

func TestConnectionRecoveryKey(t *testing.T) {
	if key, ok := canonicalControlKey("connection-recovery"); !ok || key != "connection_recovery" {
		t.Fatalf("%q %t", key, ok)
	}
	if treatsOffAsClear("connection_recovery") {
		t.Error("off is a clear")
	}
	if validateControlValue("connection_recovery", "on") != nil || validateControlValue("connection_recovery", "maybe") == nil {
		t.Error("the values are not on and off")
	}
}

// status shows the whole notice inside 80 columns and top shows one alert.
func TestOfflineNoticeInStatusAndTop(t *testing.T) {
	reveals := "The relay learns your public address and that you contact the platform, and this sentence is long enough to need a second row."
	s := &NodeSnapshot{Offline: &SnapshotOffline{
		Since:   time.Unix(1_800_000_000, 0),
		Problem: "Sign-in to the platform timed out.",
		Steps:   []SnapshotOfflineStep{{Do: "urnet-tools set connection-recovery on", Reveals: reveals}},
	}}
	out := &strings.Builder{}
	if err := renderStatusRows(out, makeStatusRows(Provider{Running: true}, s, ExtenderReading{}, nil), 80, false); err != nil {
		t.Fatal(err)
	}
	words := strings.Join(strings.Fields(strings.ReplaceAll(out.String(), "* ", " ")), " ")
	for _, want := range []string{"direct connection is offline. Sign-in to the platform timed out.", "Try 1 urnet-tools set connection-recovery on", reveals} {
		if !strings.Contains(words, want) {
			t.Errorf("status misses %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if 80 < utf8.RuneCountInString(line) {
			t.Errorf("wide row %q", line)
		}
	}
	alerts := topAlerts(s, ExtenderReading{}, nil, time.Time{})
	if len(alerts) != 1 || alerts[0].key != "offline" || !strings.Contains(alerts[0].text, "Sign-in") {
		t.Fatalf("alerts %+v", alerts)
	}
	if rows := offlineRows(nil); rows != nil {
		t.Fatalf("rows with no notice: %v", rows)
	}
}
