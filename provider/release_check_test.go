package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/urnettools"
)

var testReleaseNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

func testRelease(tag string, age time.Duration) urnettools.LatestRelease {
	return urnettools.LatestRelease{Tag: tag, PublishedAt: testReleaseNow.Add(-age)}
}

func TestReleaseWarningInContainerIsImmediate(t *testing.T) {
	settings := defaultReleaseCheckSettings()
	finding := releaseWarning("v3.23.0-fix.35.5", testRelease("v3.23.0-fix.35.6", time.Minute), containerDocker, "", testReleaseNow, settings)
	if finding == nil {
		t.Fatal("no warning for a container that is behind")
	}
	for _, want := range []string{"v3.23.0-fix.35.6", "v3.23.0-fix.35.5"} {
		if !strings.Contains(finding.Title, want) {
			t.Errorf("title lacks %q: %s", want, finding.Title)
		}
	}
	for _, want := range []string{"docker compose pull && docker compose up -d", "docker pull " + stateContainerImage, "state volume"} {
		if !strings.Contains(finding.Fix, want) {
			t.Errorf("fix lacks %q:\n%s", want, finding.Fix)
		}
	}
	if podman := releaseWarning("v3.23.0-fix.35.5", testRelease("v3.23.0-fix.35.6", 0), containerPodman, "", testReleaseNow, settings); podman == nil || !strings.Contains(podman.Fix, "podman compose pull") {
		t.Fatalf("podman: %+v", podman)
	}
	if k8s := releaseWarning("v3.23.0-fix.35.5", testRelease("v3.23.0-fix.35.6", 0), containerKubernetes, "", testReleaseNow, settings); k8s == nil || !strings.Contains(k8s.Fix, "kubectl rollout restart") {
		t.Fatalf("kubernetes: %+v", k8s)
	}
}

func TestReleaseWarningOutsideContainerWaitsForTheUpdater(t *testing.T) {
	settings := defaultReleaseCheckSettings()
	fresh := testRelease("v3.23.0-fix.35.6", 2*24*time.Hour)
	if finding := releaseWarning("v3.23.0-fix.35.5", fresh, "", "", testReleaseNow, settings); finding != nil {
		t.Fatalf("a release the weekly timer has not had time to install: %+v", finding)
	}
	old := testRelease("v3.23.0-fix.35.6", 9*24*time.Hour)
	finding := releaseWarning("v3.23.0-fix.35.5", old, "", "", testReleaseNow, settings)
	if finding == nil || finding.Fix != "urnet-tools update" || !strings.Contains(finding.Summary, "9 days after its release") {
		t.Fatalf("an old release: %+v", finding)
	}
	// a package manager's command replaces urnet-tools update
	managed := releaseWarning("v3.23.0-fix.35.5", old, "", "apt install --only-upgrade urnetwork-provider", testReleaseNow, settings)
	if managed == nil || managed.Fix != "apt install --only-upgrade urnetwork-provider" {
		t.Fatalf("package manager: %+v", managed)
	}
	// a feed that gives no date is reported at once
	undated := urnettools.LatestRelease{Tag: "v3.23.0-fix.35.6"}
	if finding := releaseWarning("v3.23.0-fix.35.5", undated, "", "", testReleaseNow, settings); finding == nil {
		t.Fatal("an undated release is not reported")
	}
}

func TestReleaseWarningSaysNothingForCurrentOrUnknownBuilds(t *testing.T) {
	settings := defaultReleaseCheckSettings()
	latest := testRelease("v3.23.0-fix.35.6", 30*24*time.Hour)
	for _, running := range []string{
		"v3.23.0-fix.35.6", // the latest
		"3.23.0-fix.35.6",  // the latest, spelled without v
		"v3.23.0-fix.35.7", // newer than published
		"",                 // no stamp
		"dev",
		"(development build)",
		"1a2b3c4",
	} {
		if finding := releaseWarning(running, latest, containerDocker, "", testReleaseNow, settings); finding != nil {
			t.Errorf("running %q: %+v", running, finding)
		}
	}
	if finding := releaseWarning("v3.23.0-fix.35.5", testRelease("nightly", 0), containerDocker, "", testReleaseNow, settings); finding != nil {
		t.Errorf("a feed tag that is no release: %+v", finding)
	}
}

func testReleaseCheck(fetch func() (urnettools.LatestRelease, error), reports *[]*stateFinding) *releaseCheck {
	return &releaseCheck{
		running:        "v3.23.0-fix.35.5",
		container:      containerDocker,
		fetch:          fetch,
		packageCommand: func() string { return "" },
		now:            func() time.Time { return testReleaseNow },
		report:         func(finding *stateFinding) { *reports = append(*reports, finding) },
		settings:       &releaseCheckSettings{},
	}
}

func TestReleaseCheckReportsOnceAndLeavesAFailedFeedQuiet(t *testing.T) {
	var reports []*stateFinding
	check := testReleaseCheck(func() (urnettools.LatestRelease, error) {
		return testRelease("v3.23.0-fix.35.6", 0), nil
	}, &reports)
	check.check()
	if len(reports) != 1 {
		t.Fatalf("reports: %+v", reports)
	}

	reports = nil
	failing := testReleaseCheck(func() (urnettools.LatestRelease, error) {
		return urnettools.LatestRelease{}, errors.New("github unreachable")
	}, &reports)
	failing.check()
	if len(reports) != 0 {
		t.Fatalf("a feed that can't be read said %+v", reports)
	}
}

// With no interval the loop checks once, at once, and ends: no sleep and no
// clock in the test.
func TestReleaseCheckLoopChecksOnceThenEnds(t *testing.T) {
	var reports []*stateFinding
	check := testReleaseCheck(func() (urnettools.LatestRelease, error) {
		return testRelease("v3.23.0-fix.35.6", 0), nil
	}, &reports)
	stop, done := check.start(context.Background())
	defer stop()
	<-done
	if len(reports) != 1 {
		t.Fatalf("reports: %+v", reports)
	}
}

func TestReleaseCheckLoopStopsBeforeItsFirstCheck(t *testing.T) {
	var reports []*stateFinding
	check := testReleaseCheck(func() (urnettools.LatestRelease, error) {
		t.Error("the feed was asked after stop")
		return urnettools.LatestRelease{}, nil
	}, &reports)
	check.settings = &releaseCheckSettings{FirstCheckDelay: time.Hour}
	stop, done := check.start(context.Background())
	stop()
	<-done
	if len(reports) != 0 {
		t.Fatalf("reports: %+v", reports)
	}
}

func TestReleaseCheckOptOut(t *testing.T) {
	for value, want := range map[string]bool{"": false, "0": false, "false": false, "No": false, "1": true, "true": true, "yes": true} {
		got := releaseCheckDisabled(func(string) string { return value })
		if got != want {
			t.Errorf("%s=%q disabled=%v, want %v", releaseCheckOffEnv, value, got, want)
		}
	}
}
