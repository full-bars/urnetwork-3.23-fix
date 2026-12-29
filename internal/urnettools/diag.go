package urnettools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// diagClientTimeout bounds a deep (`--profile`) capture request. The
// provider gives up at 80 seconds, so this leaves it room to answer with
// its own error first.
var diagClientTimeout = 95 * time.Second

// diagLightTimeout bounds a light capture request. A light capture
// finishes in about a second on a current provider, but an older
// provider only knows the deep capture and gives up at 80 seconds, so
// the budget must cover that or a new tool would abandon a working old
// provider halfway through its only capture mode.
var diagLightTimeout = 95 * time.Second

// diagReply mirrors the provider's diagResult, carried in the control
// response's Value field as JSON. Deep is absent from older providers.
type diagReply struct {
	Dir           string   `json:"dir"`
	Files         []string `json:"files"`
	Notes         []string `json:"notes"`
	RSSBytes      uint64   `json:"rss_bytes"`
	HeapInuse     uint64   `json:"heap_inuse_bytes"`
	HeapSys       uint64   `json:"heap_sys_bytes"`
	Goroutines    int      `json:"goroutines"`
	UptimeSeconds float64  `json:"uptime_seconds"`
	Clients       int64    `json:"clients"`
	Deep          bool     `json:"deep,omitempty"`
}

type diagOptions struct {
	profile bool
	share   bool
}

const diagUsage = `usage: urnet-tools diag [--profile] [--share]

Capture a diagnostic bundle from the running provider into its state
directory (diag/<UTC timestamp>/) and print where it is.

  (default)   light capture: goroutines, heap profile as of the last
              collection, verdict and plain text evidence. No forced
              garbage collection and no CPU profile, so it is cheap
              and finishes in seconds.
  --profile   deep capture: also force a garbage collection before
              the heap profile and take a 30 second CPU profile.
              Costs real CPU on a large provider; ask for it on purpose.
  --share     also write one redacted archive next to the bundle
              (<timestamp>-share.tar.gz) that is safe to send to
              someone else. Secrets and this server's own addresses
              are replaced; proxy addresses stay visible.

The report includes a short vitals history for the last 24 hours
(memory, open files, load, goroutines and connections, with the
time each peaked), read from the running provider when it answers
and from its vitals segment files when it does not. The read is
size-bounded and forces no garbage collection.

If the provider does not answer its control socket, diag still
collects what it can reach itself (recent logs, host facts, saved
settings) into diag/<timestamp>-stuck/ and says what is missing.
It never restarts anything and opens no network port.`

func parseDiagArgs(args []string) (diagOptions, bool, error) {
	var opts diagOptions
	for _, a := range args {
		switch a {
		case "--profile":
			opts.profile = true
		case "--share":
			opts.share = true
		case "-h", "--help", "help":
			return opts, true, nil
		default:
			return opts, false, fmt.Errorf("diag: unexpected argument %q\n\n%s", a, diagUsage)
		}
	}
	return opts, false, nil
}

// cmdDiag implements `urnet-tools diag`: ask the running provider to
// write a diagnostic bundle into its state directory, collect the log
// lines the tool can reach itself, and print where it all landed. With
// --share it also writes the redacted single archive. It never
// restarts anything and opens no network port: the request goes over
// the owner-only control socket.
func cmdDiag(args []string) error {
	return runDiagCmd(args, discoverStatusFn(), os.Stdout, os.Stderr)
}

func runDiagCmd(args []string, providers []Provider, out, progress io.Writer) error {
	opts, help, err := parseDiagArgs(args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprintln(out, diagUsage)
		return nil
	}
	p, _, err := selectTargetOrSoleAccessible(providers, Target{}, false)
	if err != nil {
		if len(providers) > 1 {
			return fmt.Errorf("%w\n(diag takes no target flag: run it as the user the provider you mean runs as, without sudo, and it targets that one)", err)
		}
		return err
	}
	label := providerLabel(p)
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state directory, so its control socket cannot be found. Run `urnet-tools status` to see what was discovered", label)
	}
	sock := filepath.Join(p.StateDir, "provider.sock")

	if !p.Running {
		return collectStuckDiag(p, opts, "the provider is not running, so there is no process to capture from", out, progress)
	}
	// Fail before announcing a capture that cannot start, unless the
	// socket is simply not there: then collect what the tool can reach
	// itself, because a stuck provider is exactly when logs matter.
	if _, err := os.Stat(sock); err != nil {
		if isDiagPermissionError(err) {
			return diagTransportError(err, sock, p.StateDir, label, diagLightTimeout)
		}
		return collectStuckDiag(p, opts, fmt.Sprintf("the control socket %s is not available (%v); the provider may still be starting, or it may be stuck", sock, err), out, progress)
	}

	timeout := diagLightTimeout
	modeLine := "goroutines, heap, verdict and plain text evidence. No forced garbage collection and no CPU profile, so this is cheap and takes a few seconds"
	if opts.profile {
		timeout = diagClientTimeout
		modeLine = "goroutines, a forced garbage collection, heap, then a 30 second CPU profile. The provider keeps serving and is not restarted; this takes about 40 seconds"
	}
	fmt.Fprintf(progress, "Capturing diagnostics from %s: %s.\n", label, modeLine)
	resp, err := sendSocketRequestTimeout(sock, controlRequest{Cmd: "diag", Profile: opts.profile}, timeout)
	if err != nil {
		if isDiagPermissionError(err) {
			return diagTransportError(err, sock, p.StateDir, label, timeout)
		}
		return collectStuckDiag(p, opts, fmt.Sprintf("the provider did not answer its control socket (%v). If a deep capture was running it may still finish: look in %s for a new bundle", err, filepath.Join(p.StateDir, "diag")), out, progress)
	}
	if !resp.OK {
		if strings.HasPrefix(resp.Error, "unknown command") {
			return fmt.Errorf("provider %s is too old to know `diag`. Update it with `urnet-tools update` (then `urnet-tools hotswap` to switch without a gap), and run diag again", label)
		}
		return errors.New(strings.TrimSpace(strings.TrimPrefix(resp.Error, "diag: ")))
	}
	var r diagReply
	if err := json.Unmarshal([]byte(resp.Value), &r); err != nil || r.Dir == "" {
		return fmt.Errorf("provider %s answered diag with a reply this tool cannot read (%v); the tool and the provider are different versions, update both with `urnet-tools update`", label, err)
	}

	// Logs the provider could not reach itself (the journal belongs to
	// the init system) are collected here, into the same bundle.
	var toolNotes []string
	bundle, bundleErr := openDiagReplyBundle(p, r.Dir)
	if bundleErr != nil {
		toolNotes = append(toolNotes, "the tool could not add its own files to the bundle ("+bundleErr.Error()+")")
	} else {
		defer bundle.Close()
		toolNotes = collectToolSideLogs(p, bundle.dir)
	}

	// Vitals history for the last 24 hours, asked of the running
	// provider over the control socket with the segment files as
	// fallback. The tool-written vitals.txt is the only form of the
	// history that may enter the --share archive, and it is written
	// before any archive is built. Like the log collection, a
	// failure here is a note, never an error: the capture itself
	// already succeeded.
	vitalsText, vitalsOK := diagVitalsHistoryText(p, sock, true)
	vitalsWritten := false
	if vitalsOK && bundleErr == nil {
		if err := writeDiagVitalsFile(bundle.dir, vitalsText); err != nil {
			toolNotes = append(toolNotes, "could not write vitals.txt into the bundle ("+err.Error()+")")
		} else {
			vitalsWritten = true
		}
	} else if !vitalsOK {
		toolNotes = append(toolNotes, "no vitals history was readable from the provider socket or the segment files, so the last-24-hours section is missing")
	}
	files := r.Files
	if vitalsWritten {
		files = append(append([]string{}, r.Files...), "vitals.txt")
	}

	// An older provider has no Deep flag but always took a CPU profile,
	// so its presence also means the deep capture happened.
	deepish := r.Deep
	for _, f := range r.Files {
		if f == "cpu.pb.gz" {
			deepish = true
		}
	}
	heapNote := "light capture, no forced GC"
	if deepish {
		heapNote = "deep capture, after GC"
	}
	bundleDir := r.Dir
	if bundleErr == nil {
		bundleDir = bundle.dir.Path()
	}
	fmt.Fprintf(out, "Diagnostic bundle: %s\n", bundleDir)
	fmt.Fprintf(out, "  memory (RSS) %s   heap in use %s (%s)   heap reserved %s\n",
		formatBytes(float64(r.RSSBytes)), formatBytes(float64(r.HeapInuse)), heapNote, formatBytes(float64(r.HeapSys)))
	fmt.Fprintf(out, "  goroutines %d   clients %d   uptime %s\n",
		r.Goroutines, r.Clients, (time.Duration(r.UptimeSeconds * float64(time.Second))).Round(time.Second))
	fmt.Fprintf(out, "  files: %s\n", strings.Join(files, ", "))
	for _, n := range r.Notes {
		fmt.Fprintf(out, "  note: %s\n", n)
	}
	for _, n := range toolNotes {
		fmt.Fprintf(out, "  note: %s\n", n)
	}
	if vitalsOK {
		fmt.Fprintf(out, "\n%s", vitalsText)
	}
	if opts.share {
		if bundleErr != nil {
			return fmt.Errorf("share archive: cannot open the bundle: %w", bundleErr)
		}
		archive, serr := buildShareArchive(bundle)
		if serr != nil {
			return fmt.Errorf("%w\n(the bundle at %s is complete; only the share archive failed)", serr, bundleDir)
		}
		fmt.Fprintf(out, "Share archive: %s\n", archive)
		fmt.Fprintf(out, "  safe to send: secrets removed, proxy addresses kept, this server's own addresses replaced. Heap, CPU and goroutine profiles are left out (see SHARE-NOTES.txt inside).\n")
	} else {
		fmt.Fprintf(out, "Read summary.txt first. The bundle can contain session tokens, so do not post it publicly. For a copy that is safe to send, run `urnet-tools diag --share`.\n")
	}
	return nil
}

func isDiagPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}

// diagTransportError turns a socket failure into a message that says
// what to do. Permission failures stay hard errors (wrong user: a
// bundle written by the wrong user helps nobody); the caller routes
// the other failures to the stuck-provider collection instead.
func diagTransportError(err error, sock, stateDir, label string, timeout time.Duration) error {
	var ne net.Error
	switch {
	case isDiagPermissionError(err):
		return fmt.Errorf("not allowed to open the control socket %s (%v). It is owner-only: run `urnet-tools diag` as the user provider %s runs as, or with sudo", sock, err, label)
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || isWinsockNetDown(err):
		return fmt.Errorf("the control socket %s is not available (%v), so the provider cannot be asked. It may still be starting, or it may predate the control socket. Check `urnet-tools status`, wait a minute if it just started, and run diag again", sock, err)
	case errors.As(err, &ne) && ne.Timeout(), errors.Is(err, os.ErrDeadlineExceeded):
		return fmt.Errorf("provider %s did not answer within %s. A capture may still be finishing: look in %s for a new bundle, and try again in a minute. If it keeps happening the provider is overloaded, which is itself worth noting", label, timeout, filepath.Join(stateDir, "diag"))
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return fmt.Errorf("the connection to provider %s closed before it answered. If a hot swap or restart was in progress the capture was abandoned and left no files; run diag again once `urnet-tools status` shows it running", label)
	}
	return fmt.Errorf("could not ask provider %s for a capture over %s: %v", label, sock, err)
}
