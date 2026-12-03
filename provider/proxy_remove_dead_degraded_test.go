package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

// TestDocoptRefusesDegradedDurationValue pins the docopt-go quirk behind the
// lift in cli_degraded_duration.go: for the [--degraded[=<duration>]] grammar
// the library takes the bare flag and refuses the documented
// --degraded=<duration> spelling. If a future docopt accepts it, this fails
// and the lift can be retired.
func TestDocoptRefusesDegradedDurationValue(t *testing.T) {
	parser := &docopt.Parser{HelpHandler: docopt.NoHelpHandler}
	if _, err := parser.ParseArgs(mainUsage(), []string{"proxy", "remove-dead", "--degraded"}, "test"); err != nil {
		t.Fatalf("bare --degraded must parse: %v", err)
	}
	if _, err := parser.ParseArgs(mainUsage(), []string{"proxy", "remove-dead", "--degraded=48h"}, "test"); err == nil {
		t.Fatal("docopt-go accepted --degraded=48h; the lift in cli_degraded_duration.go may no longer be needed")
	}
}

// TestRemoveDeadDegradedDurationValueIsAccepted proves the spelling the help
// text offers works: the value is lifted before docopt and reaches the
// remove-dead handler, which then applies the operator's threshold.
func TestRemoveDeadDegradedDurationValueIsAccepted(t *testing.T) {
	usage := fmt.Sprintf(mainUsage(), DefaultApiUrl, DefaultConnectUrl)

	opts, err := parseProviderArgs(usage, []string{"proxy", "remove-dead", "--degraded=168h", "--preview"})
	if err != nil {
		t.Fatalf("parse --degraded=168h: %v", err)
	}
	if got, _ := opts.String("--degraded"); got != "168h" {
		t.Fatalf("--degraded = %q, want 168h", got)
	}
	if preview, _ := opts.Bool("--preview"); !preview {
		t.Fatal("--preview was lost")
	}

	// Another command keeps its own words: the lift must not rewrite them.
	other := []string{"proxy", "summary", "--degraded=1h"}
	if args, duration := liftDegradedDuration(other); duration != "" || args[2] != "--degraded=1h" {
		t.Fatalf("rewrote another command: %v %q", args, duration)
	}

	// Everything after -- is a literal argument for the command being run.
	// A wrapper or a shell may hand those words through untouched.
	literal := []string{"proxy", "auth", "add", "alice", "--", "remove-dead", "--degraded=24h"}
	if args, duration := liftDegradedDuration(literal); duration != "" || args[6] != "--degraded=24h" {
		t.Fatalf("rewrote a literal argument: %v %q", args, duration)
	}

	// The value reaches the handler: 48h down at --degraded=24h is degraded.
	withTempHome(t)
	downSince := time.Now().Add(-48 * time.Hour).Format(time.RFC3339)
	if err := writeProxyState(&ProxyState{
		StartedAt: time.Now().Add(-80 * time.Minute),
		Proxies: map[string]ProxyEntry{
			"3.3.3.3:1080": {ID: 1, Health: "offline", Source: "file", DownSince: downSince},
		},
	}); err != nil {
		t.Fatal(err)
	}
	opts, err = parseProviderArgs(usage, []string{"proxy", "remove-dead", "--degraded=24h", "--preview"})
	if err != nil {
		t.Fatalf("parse --degraded=24h: %v", err)
	}
	out := captureOutput(t, func() { proxyRemoveDead(opts) })
	if !strings.Contains(out, "degraded (offline > 24h 0m)") {
		t.Fatalf("handler did not apply the lifted 24h threshold; output:\n%s", out)
	}
	if !strings.Contains(out, "3.3.3.3:1080") {
		t.Fatalf("48h-down proxy not listed as degraded; output:\n%s", out)
	}
}
