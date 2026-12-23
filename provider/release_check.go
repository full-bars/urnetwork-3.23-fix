package main

// The running provider's release check. A provider that nothing updates says
// so, with the command that updates it, when the latest release of this fork
// is newer than this build. Nothing updates a provider in a container: its
// binary is the image's, and only a new image replaces it. Everywhere else the
// weekly update timer or a package manager updates it, so a release is
// reported only once it is older than that updater's interval and the build
// still runs the old version.
//
// The check only reads the feed urnet-tools update installs from. It never
// installs. It runs in the process that owns the run (provide, or the
// supervisor of provide --all-operators), never in an operator child, so a
// host asks the feed once per interval.

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/urnettools"
)

// The release check's timing.
type releaseCheckSettings struct {
	// FirstCheckDelay is the wait after start before the first check, so a
	// provider that exits at once, such as one restarting in a loop, asks the
	// feed nothing: 2 minutes. Non-positive checks at once.
	FirstCheckDelay time.Duration
	// CheckInterval is the wait between checks: 6 hours. Non-positive checks
	// only once.
	CheckInterval time.Duration
	// CheckJitter is the most added at random to each wait, so the providers
	// of a fleet restarted together don't ask the feed together: 1 hour.
	// Non-positive adds nothing.
	CheckJitter time.Duration
	// UpdaterGrace is how long after its publication an updater outside a
	// container should have installed a release: the weekly update timer's
	// interval and a day. Only an older release is reported there.
	UpdaterGrace time.Duration
}

func defaultReleaseCheckSettings() *releaseCheckSettings {
	return &releaseCheckSettings{
		FirstCheckDelay: 2 * time.Minute,
		CheckInterval:   6 * time.Hour,
		CheckJitter:     time.Hour,
		UpdaterGrace:    8 * 24 * time.Hour,
	}
}

// A build stamp that names a release, as opposed to "dev" or a bare commit.
var releaseStampPattern = regexp.MustCompile(`^[vV]?\d+\.\d+\.\d+`)

// releaseWarning is what to tell the operator of a provider that runs
// running while latest is the newest release, nil for nothing: running is the
// latest, or isn't a release, or an updater will install the release in time.
// packageCommand is the command of the package manager that owns the binary,
// or "".
func releaseWarning(running string, latest urnettools.LatestRelease, container string, packageCommand string, now time.Time, settings *releaseCheckSettings) *stateFinding {
	if !releaseStampPattern.MatchString(strings.TrimSpace(running)) || !releaseStampPattern.MatchString(latest.Tag) {
		return nil
	}
	if urnettools.CompareReleaseTags(latest.Tag, running) <= 0 {
		return nil
	}
	finding := &stateFinding{Title: fmt.Sprintf("provider %s is out, and this provider runs %s", latest.Tag, strings.TrimSpace(running))}
	if container != "" {
		finding.Summary = "This provider runs in a container, which never updates itself: only a new image does. A provider that falls behind misses fixes to providing."
		finding.Fix = releaseContainerFix(container)
		return finding
	}
	age := now.Sub(latest.PublishedAt)
	if !latest.PublishedAt.IsZero() && age < settings.UpdaterGrace {
		return nil
	}
	since := "since its release"
	if !latest.PublishedAt.IsZero() {
		since = fmt.Sprintf("%d days after its release", int(age.Hours()/24))
	}
	if packageCommand != "" {
		finding.Summary = fmt.Sprintf("A package manager updates this provider, but %s it still runs the older build.", since)
		finding.Fix = packageCommand
		return finding
	}
	finding.Summary = fmt.Sprintf("Nothing has updated this provider %s. The update timer, when installed, runs weekly, and a provider run by hand is never updated.", since)
	finding.Fix = "urnet-tools update"
	return finding
}

// The commands that move a container onto the newest image.
func releaseContainerFix(container string) string {
	if container == containerKubernetes {
		return "Roll the pods onto the new image: kubectl rollout restart <deployment or statefulset>, with imagePullPolicy: Always, or set the image to " + stateContainerImage + ".\n" +
			"Keep the state directory's volume, so the device keeps its identity."
	}
	tool := "docker"
	if container == containerPodman {
		tool = "podman"
	}
	return "With compose: " + tool + " compose pull && " + tool + " compose up -d\n" +
		"Otherwise: " + tool + " pull " + stateContainerImage + ", then remove this container and start a new one with the same command and state volume (" + tool + " rm -f <container>, then the same " + tool + " run).\n" +
		"Keep the state directory's volume, so the device keeps its identity."
}

// The parts of one release check, so tests supply their own feed and clock.
type releaseCheck struct {
	// the version this provider runs
	running   string
	container string
	fetch     func() (urnettools.LatestRelease, error)
	// the command of the package manager that owns the binary, or ""
	packageCommand func() string
	now            func() time.Time
	// tells the operator
	report   func(*stateFinding)
	settings *releaseCheckSettings
}

// check asks the feed once. A feed that can't be read says nothing.
func (self *releaseCheck) check() {
	latest, err := self.fetch()
	if err != nil {
		return
	}
	if finding := releaseWarning(self.running, latest, self.container, self.packageCommand(), self.now(), self.settings); finding != nil {
		self.report(finding)
	}
}

// start checks FirstCheckDelay after it is called and then every
// CheckInterval, each wait plus up to CheckJitter, until ctx ends or stop is
// called. stop never waits for a feed request in flight, which can take
// minutes on a bad link, so the provider's own stop is not held up. done
// closes once the loop has ended.
func (self *releaseCheck) start(ctx context.Context) (stop func(), done <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		wait := self.settings.FirstCheckDelay
		for {
			if 0 < self.settings.CheckJitter {
				wait += rand.N(self.settings.CheckJitter)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			self.check()
			if self.settings.CheckInterval <= 0 {
				return
			}
			wait = self.settings.CheckInterval
		}
	}()
	return cancel, ended
}

// startReleaseCheck runs the production check of this build, writing a framed
// block to w, until ctx ends or the returned stop is called.
func startReleaseCheck(ctx context.Context, w io.Writer, container string) (stop func()) {
	check := &releaseCheck{
		running:        RequireVersion(),
		container:      container,
		fetch:          urnettools.LatestStableRelease,
		packageCommand: urnettools.RunningPackageManagerCommand,
		now:            time.Now,
		report:         func(finding *stateFinding) { framedFinding(w, finding) },
		settings:       defaultReleaseCheckSettings(),
	}
	stop, _ = check.start(ctx)
	return stop
}
