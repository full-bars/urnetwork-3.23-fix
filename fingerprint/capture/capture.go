//go:build fingerprint_capture

// Command capture is Layer B of the fingerprint-drift harness: it refreshes the
// committed goldens from real Chrome and diffs the current Chrome against them,
// printing exactly which fields drifted so the owner knows when to bump the
// uTLS parrot and the profiles.
//
// It is gated out of the normal `go test` by the fingerprint_capture build tag
// (../README.md): it needs Docker, and -syn needs root. Build and run it with
//
//	go run -tags fingerprint_capture ./fingerprint/capture [flags]
//
// Modes:
//
//	-synthetic   regenerate the committed SYNTHETIC golden from the uTLS
//	             HelloChrome_133 profile (no Docker); reproduces what this
//	             package ships.
//	(default)    run headless Docker Chrome against the shared endpoint, capture
//	             its TLS ClientHello (and, with -quic, its QUIC Initial) at the
//	             endpoint, write the version-stamped golden, and diff the
//	             capture against the committed golden.
//
// The TCP SYN / IP TTL (JA4T) layer is NOT captured here: its ground truth is
// the OS kernel, Docker-Chrome yields only the host-Linux SYN, and it needs
// root. capture.sh wraps this tool with the tcpdump step for that layer.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/connect/fingerprint"
)

// errDrift is the capture differing from the committed golden. The process
// exits 3 for it, so a scheduled job can tell drift from a failed capture.
var errDrift = errors.New("the capture drifted from the committed golden")

// chromeBinary is a local Chrome to run in place of the Docker image. It is the
// full browser of a Chrome for Testing build, as the scheduled drift job uses.
var chromeBinary string

// tolerated is the extensions that the capture may send beyond the golden, by
// type with the payload expected for each (-tolerate-extension 12e0=0000).
var tolerated = map[uint16][]byte{}

type toleratedFlag struct{}

func (toleratedFlag) String() string { return "" }

func (toleratedFlag) Set(value string) error {
	typeText, payloadText, ok := strings.Cut(value, "=")
	if !ok {
		return fmt.Errorf("want TYPE=HEXPAYLOAD, got %q", value)
	}
	extensionType, err := strconv.ParseUint(typeText, 16, 16)
	if err != nil {
		return err
	}
	payload, err := hex.DecodeString(payloadText)
	if err != nil {
		return err
	}
	tolerated[uint16(extensionType)] = payload
	return nil
}

func main() {
	synthetic := flag.Bool("synthetic", false, "regenerate the synthetic golden from uTLS (no Docker)")
	chromeImage := flag.String("chrome-image", "chromedp/headless-shell:stable", "pinned headless Chrome Docker image")
	chromeVersion := flag.String("chrome-version", "", "the Chrome version to stamp the golden with (e.g. 141); required outside -synthetic")
	goldenDir := flag.String("golden-dir", "fingerprint/testdata/fingerprints", "directory to write goldens into")
	captureQuic := flag.Bool("quic", false, "also capture the QUIC Initial (forces Chrome onto h3)")
	timeout := flag.Duration("timeout", 60*time.Second, "how long to wait for Chrome to connect")
	flag.StringVar(&chromeBinary, "chrome-binary", "", "run this local Chrome binary instead of the Docker image (a Chrome for Testing build)")
	flag.Var(toleratedFlag{}, "tolerate-extension", "an extension the capture may send beyond the golden, as TYPE=HEXPAYLOAD in hex (repeatable). The payload must match, so a changed one still drifts")
	failOnDrift := flag.Bool("fail-on-drift", false, "exit non-zero when the capture differs from the committed golden (the scheduled drift job sets it)")
	localBrowser := flag.String("local-browser", "", "capture a locally installed Chromium browser instead of Docker; \"auto\" or a browser binary path")
	flag.Parse()

	if err := run(*synthetic, *localBrowser, *chromeImage, *chromeVersion, *goldenDir, *captureQuic, *timeout, *failOnDrift); err != nil {
		fmt.Fprintf(os.Stderr, "capture: %s\n", err)
		if errors.Is(err, errDrift) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

func run(synthetic bool, localBrowser string, chromeImage string, chromeVersion string, goldenDir string, captureQuic bool, timeout time.Duration, failOnDrift bool) error {
	if synthetic {
		return writeSyntheticGolden(goldenDir)
	}
	if localBrowser != "" {
		browserPath := localBrowser
		if localBrowser == "auto" {
			browserPath = ""
		}
		// QUIC capture from a local browser is not wired; the TLS hello is what
		// the camouflage carrier needs (QUIC conformance is out of scope here).
		return captureLocalBrowserTlsClientHello(browserPath, chromeVersion, goldenDir, timeout)
	}
	if chromeVersion == "" {
		return fmt.Errorf("-chrome-version is required (stamp the golden with the real Chrome version)")
	}
	if err := captureTlsClientHello(chromeImage, chromeVersion, goldenDir, timeout, failOnDrift); err != nil {
		return err
	}
	if captureQuic {
		if err := captureQuicInitial(chromeImage, chromeVersion, goldenDir, timeout); err != nil {
			return err
		}
	}
	return nil
}

// writeSyntheticGolden reproduces the committed synthetic golden from the
// impl-independent uTLS generator.
func writeSyntheticGolden(goldenDir string) error {
	raw, err := fingerprint.GenerateChromeHello(fingerprint.ServerName)
	if err != nil {
		return err
	}
	path := filepath.Join(goldenDir, filepath.Base(fingerprint.GoldenChrome133Synthetic.Path))
	if err := fingerprint.WriteGoldenFile(path, raw); err != nil {
		return err
	}
	fmt.Printf("wrote synthetic golden %s (%d bytes, uTLS HelloChrome_133)\n", path, len(raw))
	return nil
}

// captureTlsClientHello runs headless Docker Chrome against the tcp endpoint,
// captures its ClientHello, writes the version-stamped golden, and diffs it
// against the committed synthetic golden.
func captureTlsClientHello(chromeImage string, chromeVersion string, goldenDir string, timeout time.Duration, failOnDrift bool) error {
	// bind on all interfaces so the container reaches it; on Linux Docker with
	// --network host the container shares the host loopback.
	endpoint, err := fingerprint.NewEndpoint(fingerprint.EndpointOptions{BindHost: "0.0.0.0"})
	if err != nil {
		return err
	}
	defer endpoint.Close()
	url := fmt.Sprintf("https://%s:%d/", fingerprint.ServerName, endpoint.Port())

	fmt.Printf("endpoint listening on :%d, running Chrome from %s against %s\n", endpoint.Port(), chromeImage, url)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// Chrome exits on its own after the load. A failed docker run still counts
	// when its hello was captured, and is the reason when none was.
	runErr := runDockerChrome(ctx, chromeImage, endpoint.Port(), url, false)

	// the endpoint listens on every interface, so a stray connection can
	// arrive first. The capture is the first hello that names the endpoint.
	var captured fingerprint.CapturedClientHello
	var got *fingerprint.ClientHelloFingerprint
	for _, capture := range endpoint.CapturedClientHellos() {
		parsed, err := fingerprint.ParseClientHello(capture.Message)
		if err != nil || parsed.ServerName != fingerprint.ServerName {
			continue
		}
		captured, got = capture, parsed
		break
	}
	if got == nil {
		if runErr != nil {
			return fmt.Errorf("no client hello for %s was captured, and the docker run failed: %w", fingerprint.ServerName, runErr)
		}
		return fmt.Errorf("Chrome connected but no client hello for %s was captured", fingerprint.ServerName)
	}
	if runErr != nil && ctx.Err() == nil {
		// a run that the timeout ended is normal: the headless shell does not
		// exit by itself once the page has loaded
		fmt.Fprintf(os.Stderr, "capture: warning: the docker run ended with an error after the hello was captured: %s\n", runErr)
	}
	got.RecordCount = captured.RecordCount

	path := filepath.Join(goldenDir, fmt.Sprintf("chrome-%s-clienthello.bin", chromeVersion))
	if err := fingerprint.WriteGoldenFile(path, captured.Message); err != nil {
		return err
	}
	fmt.Printf("wrote real golden %s (%d bytes, Chrome %s)\n", path, len(captured.Message), chromeVersion)
	if err := writeCaptureMeta(strings.TrimSuffix(path, ".bin")+".meta.json", chromeImage, chromeVersion, captured, timeout); err != nil {
		return err
	}

	// diff the real capture against the committed real golden, so the
	// owner sees exactly where the parrot trails real Chrome.
	golden, err := fingerprint.LoadGolden(fingerprint.GoldenChrome158)
	if err != nil {
		return err
	}
	// the expectations come from the golden, so a browser that changed its ALPN
	// list or dropped ALPS is a drift, and a navigation arrives in one record.
	opts := fingerprint.DiffOptions{
		ExpectedServerName:        fingerprint.ServerName,
		ExpectedAlpnProtocols:     golden.Fingerprint.AlpnProtocols,
		ExpectApplicationSettings: len(golden.Fingerprint.AlpsProtocols) != 0,
		ExpectRecordCount:         1,
		TolerateExtensions:        tolerated,
	}
	drifts := fingerprint.Diff(golden.Fingerprint, got, opts)
	fmt.Println(fingerprint.FormatDrift(fingerprint.GoldenChrome158, drifts))
	if failOnDrift && len(drifts) != 0 {
		return fmt.Errorf("%w: %d field(s)", errDrift, len(drifts))
	}
	return nil
}

// captureQuicInitial runs headless Docker Chrome forced onto h3 against the quic
// endpoint, captures its first Initial, writes the golden, and prints the
// long-header version and padding.
func captureQuicInitial(chromeImage string, chromeVersion string, goldenDir string, timeout time.Duration) error {
	endpoint, err := fingerprint.NewQuicEndpoint(fingerprint.QuicEndpointOptions{BindHost: "0.0.0.0"})
	if err != nil {
		return err
	}
	defer endpoint.Close()
	udpAddr := endpoint.Addr().String()
	_, portText, _ := splitHostPort(udpAddr)
	url := fmt.Sprintf("https://%s:%s/", fingerprint.ServerName, portText)

	fmt.Printf("quic endpoint on %s, running Chrome (forced h3) against %s\n", udpAddr, url)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// a failed docker run still counts when its Initial was captured
	if err := runDockerChrome(ctx, chromeImage, portFromText(portText), url, true); err != nil {
		fmt.Fprintf(os.Stderr, "capture: warning: the docker run (quic) ended with an error: %s\n", err)
	}

	initials := endpoint.CapturedInitials()
	if len(initials) == 0 {
		return fmt.Errorf("Chrome connected but no quic initial was captured (did it fall back to tcp?)")
	}
	got, err := fingerprint.ParseQuicInitial(initials[0])
	if err != nil {
		return err
	}
	path := filepath.Join(goldenDir, fmt.Sprintf("chrome-%s-quic-initial.bin", chromeVersion))
	if err := fingerprint.WriteGoldenFile(path, initials[0]); err != nil {
		return err
	}
	fmt.Printf("wrote quic golden %s (%d bytes); version %08x, type %s, padded to %d\n",
		path, len(initials[0]), got.Version, got.PacketType, got.DatagramLength)
	return nil
}

// writeCaptureMeta records where a capture came from: the exact browser
// version, the platform, how it was run and the shape of the hello. A drift
// report needs it, because a major version alone does not say which build it was.
func writeCaptureMeta(path string, chromeImage string, chromeVersion string, captured fingerprint.CapturedClientHello, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var versionCmd *exec.Cmd
	source := "real Chromium headless shell in Docker (" + chromeImage + "), captured at the local fingerprint endpoint"
	browser := chromeImage
	if chromeBinary != "" {
		versionCmd = exec.CommandContext(ctx, chromeBinary, "--version")
		source = "real Chrome from a local binary, captured at the local fingerprint endpoint"
		browser = chromeBinary
	} else {
		versionCmd = exec.CommandContext(ctx, "docker", "run", "--rm", "--entrypoint", "/headless-shell/headless-shell", chromeImage, "--version")
	}
	browserVersion := "unknown"
	if out, err := versionCmd.Output(); err == nil {
		browserVersion = strings.TrimSpace(string(out))
	}
	meta := map[string]any{
		"chrome_version":  chromeVersion,
		"browser_version": browserVersion,
		"capture_date":    time.Now().UTC().Format("2006-01-02"),
		"source":          source,
		"browser":         browser,
		"platform":        runtime.GOOS + "/" + runtime.GOARCH,
		"server_name":     fingerprint.ServerName,
		"record_count":    captured.RecordCount,
		"message_bytes":   len(captured.Message),
		"synthetic":       false,
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// runDockerChrome runs headless Chrome from a pinned image against url, mapping
// the endpoint name to the host loopback. forceQuic adds the flags that make
// Chrome speak h3 to the endpoint. it trusts the endpoint with
// --ignore-certificate-errors, which does not alter the ClientHello or the
// Initial (it is a post-handshake policy).
func runDockerChrome(ctx context.Context, chromeImage string, port int, url string, forceQuic bool) error {
	// --dump-dom makes the browser load the page and exit. --ignore-certificate-errors
	// and the host rule point it at the local endpoint.
	flags := []string{
		"--headless=new", "--no-sandbox", "--disable-gpu", "--dump-dom",
		"--ignore-certificate-errors",
		fmt.Sprintf("--host-resolver-rules=MAP %s 127.0.0.1", fingerprint.ServerName),
	}
	if forceQuic {
		flags = append(flags,
			"--enable-quic",
			fmt.Sprintf("--origin-to-force-quic-on=%s:%d", fingerprint.ServerName, port),
		)
	}
	flags = append(flags, url)

	var cmd *exec.Cmd
	if chromeBinary != "" {
		// a local browser gets a fresh profile, so no earlier visit leaves a
		// session behind that would change the first flight.
		profile, err := os.MkdirTemp("", "chrome-capture-profile-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(profile)
		profileArg := profile
		if strings.HasSuffix(strings.ToLower(chromeBinary), ".exe") {
			// a Windows browser started from WSL reads its profile as a Windows path
			if out, err := exec.Command("wslpath", "-w", profile).Output(); err == nil {
				profileArg = strings.TrimSpace(string(out))
			}
		}
		cmd = exec.CommandContext(ctx, chromeBinary, append([]string{"--user-data-dir=" + profileArg}, flags...)...)
	} else {
		// the image's own entrypoint starts a remote-debugging server and
		// ignores the url, so the browser binary runs directly.
		args := []string{"run", "--rm", "--network", "host", "--entrypoint", "/headless-shell/headless-shell", chromeImage}
		cmd = exec.CommandContext(ctx, "docker", append(args, flags...)...)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Chrome exits on its own after loading; the capture happens at the
	// endpoint during the handshake regardless of the page result. The exit
	// status goes back to the caller, which decides whether it matters.
	runErr := cmd.Run()
	// give the endpoint a moment to record the handshake it already read.
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	return runErr
}

// splitHostPort splits a host:port, tolerating ipv6 brackets.
func splitHostPort(address string) (host string, port string, ok bool) {
	for i := len(address) - 1; 0 <= i; i -= 1 {
		if address[i] == ':' {
			return address[:i], address[i+1:], true
		}
	}
	return address, "", false
}

// portFromText parses a decimal port, returning 0 on error (the caller has
// already used the text form for the url).
func portFromText(text string) int {
	port := 0
	for _, r := range text {
		if r < '0' || '9' < r {
			return port
		}
		port = port*10 + int(r-'0')
	}
	return port
}
