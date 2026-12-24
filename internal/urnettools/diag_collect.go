package urnettools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Tool-side diag collection: the parts the running provider cannot
// supply itself. Log lines come from the journal, the RAM log, the
// OpenRC log files or the process output fd, whichever this user can
// actually read; host facts come from /proc and the process table.
// When the control socket does not answer (a stuck provider), this is
// the whole bundle: the summary says plainly what is missing.

const (
	diagToolLogLines = 3000
	diagToolMaxLine  = 4096
)

// diagToolIsRoot reports whether this tool runs as root. Root must not
// trust paths the provider account controls, so it opens them by stricter
// rules than an ordinary user does. It is a variable so tests can check
// those rules without being root.
var diagToolIsRoot = func() bool { return os.Geteuid() == 0 }

// diagLogsFn is the log collection seam for tests.
var diagLogsFn = collectDiagLogs

var (
	diagProxyUserinfoRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/@:"']+:[^\s/@"]+@`)
	diagBareUserinfoRe  = regexp.MustCompile(`([^\s/@:"']+:[^\s/@"]+)@([^\s/:"']+:\d+)`)
	diagHostPortCredsRe = regexp.MustCompile(`((?:[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+|\d{1,3}(?:\.\d{1,3}){3}|\[[0-9a-fA-F:]+\]):\d+:)[^\s:@/"]+:[^\s@/\]"]+`)
	diagWebhookRe       = regexp.MustCompile(`https?://[^\s"']*(?:/api/webhooks/|hooks\.slack\.com/services/)[^\s"']*`)
	diagJWTRe           = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}`)
	diagJSONSecretRe    = regexp.MustCompile(`(?i)(["'](?:password|passwd|pwd|token|secret|api[_-]?key|access[_-]?key|client[_-]?id|network[_-]?id|username|user)["']\s*:\s*)("[^"]*"|'[^']*'|-?\d+(?:\.\d+)?)`)
	diagSecretAssignRe  = regexp.MustCompile(`(?i)\b([A-Za-z0-9_-]*(?:password|passwd|pwd|token|secret|api[_-]?key|access[_-]?key|client[_-]?id|network[_-]?id)[A-Za-z0-9_-]*)(\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)
	diagStoredCurrentRe = regexp.MustCompile(`(?i)\b(stored|current)(\s*=\s*)("[^"]*"|'[^']*'|[^\s,;()]+)`)
	diagIdentityRe      = regexp.MustCompile(`(?i)(\bidentity\s+(?:via\s+renewal:\s*)?)([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)
	diagClientIDSpaceRe = regexp.MustCompile(`(?i)\b(client[_-]?id\s+)("[^"]*"|'[^']*'|[A-Za-z0-9._-]*\d[A-Za-z0-9._-]*)`)
	diagBearerRe        = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=\-]+`)
	diagParenUserRe     = regexp.MustCompile(`\(user [^)]+\)`)
	diagUserAssignRe    = regexp.MustCompile(`(?i)\b(user(name)?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)
	diagBareUsernameRe  = regexp.MustCompile(`\b(user\s+)([A-Za-z0-9._-]*\d[A-Za-z0-9._-]*)`)
	// diagIdShapeRe matches every textual shape a connect.Id takes:
	// Id.String and its JSON form are the dashed lowercase UUID, and
	// ParseId also accepts the same 16 bytes undashed (32 hex chars, the
	// form hex.EncodeToString(Id.Bytes()) produces). Client, network,
	// user and instance ids are all Ids, so this one shape covers them
	// all, in whatever words a log line wraps them.
	diagIdShapeRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[0-9a-fA-F]{32}`)
)

func diagIsIdChar(c byte) bool {
	return c == '-' || c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// diagIsHostChar reports whether c can appear in a host name label.
func diagIsHostChar(c byte) bool {
	return c == '-' || c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// diagIsHostLabelStart reports whether c can start a host name label.
func diagIsHostLabelStart(c byte) bool {
	return c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// diagIdShapeFree reports whether the id shape at [start,end) in s
// stands alone: a letter, digit, hyphen or underscore touching it on
// either side means it is part of a larger token (a JWT segment, a
// hyphenated word), and a following colon+digit means a host:port
// proxy address whose host merely reads like an id. An id joined by
// a dot to another host label on either side (<id>.example,
// sub.<id>.example.com, example.<id>) is part of a host name such as
// a proxy address, with or without a port, so it is not free either.
// A sentence period does not join: the dot in "client <id>." is
// followed by a space or the end of the text, not by a host label,
// so the id there stays free and is replaced. Timestamps never
// match the shape at all (their groups are the wrong lengths).
func diagIdShapeFree(s string, start, end int) bool {
	if start > 0 {
		if diagIsIdChar(s[start-1]) {
			return false
		}
		if s[start-1] == '.' && start >= 2 && diagIsHostChar(s[start-2]) {
			return false
		}
	}
	if end < len(s) {
		if diagIsIdChar(s[end]) {
			return false
		}
		if s[end] == ':' && end+1 < len(s) && '0' <= s[end+1] && s[end+1] <= '9' {
			return false
		}
		if s[end] == '.' && end+1 < len(s) && diagIsHostLabelStart(s[end+1]) {
			return false
		}
	}
	return true
}

func diagIdCanon(raw string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '-':
			return -1
		case 'A' <= r && r <= 'F':
			return r + ('a' - 'A')
		default:
			return r
		}
	}, raw)
}

// diagReplaceIdShapes replaces every standalone id shape in s with
// repl, whatever words surround it.
func diagReplaceIdShapes(s, repl string) string {
	return diagReplaceIdShapesHosts(s, repl, nil)
}

// diagReplaceIdShapesHosts is diagReplaceIdShapes plus the known
// proxy hosts: an id shape that is a label of a known proxy host is
// part of a proxy address wherever it appears, so it stays visible
// even in an occurrence with no dot or port around it.
func diagReplaceIdShapesHosts(s, repl string, hosts map[string]bool) string {
	exempt := diagIdHostLabelCanons(hosts)
	locs := diagIdShapeRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		if !diagIdShapeFree(s, loc[0], loc[1]) || exempt[diagIdCanon(s[loc[0]:loc[1]])] {
			continue
		}
		b.WriteString(s[last:loc[0]])
		b.WriteString(repl)
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func diagStandinValues(standins map[string]string) map[string]bool {
	if len(standins) == 0 {
		return nil
	}
	out := make(map[string]bool, len(standins))
	for _, standin := range standins {
		out[standin] = true
	}
	return out
}

func diagIsStandinValue(value string, preserve map[string]bool) bool {
	if len(preserve) == 0 {
		return false
	}
	return preserve[strings.Trim(value, `"'`)]
}

// diagScrubText removes credential material from text while keeping
// proxy addresses (host and port). It mirrors the provider-side scrub
// in provider/diag_text.go; both are pinned by tests.
func diagScrubText(text string) string {
	return diagScrubTextPreserving(text, nil)
}

// diagScrubTextPreserving is diagScrubText plus one share-only
// refinement: a value that is already an id stand-in (see
// diagReplaceIds) is kept recognisable even under a secret-keyed
// context such as "client_id":"..." or client_id=..., where the
// plain scrubber would collapse it to REDACTED and lose which id it
// was. The stand-in itself carries no part of the real id, so
// keeping it leaks only that the same id appeared twice.
func diagScrubTextPreserving(text string, preserve map[string]bool) string {
	return diagScrubTextPreservingHosts(text, preserve, nil)
}

// diagScrubTextPreservingHosts is diagScrubTextPreserving plus the
// known proxy hosts, whose id-shaped labels stay visible (see
// diagReplaceIdShapesHosts).
func diagScrubTextPreservingHosts(text string, preserve map[string]bool, hosts map[string]bool) string {
	s := text
	s = diagProxyUserinfoRe.ReplaceAllString(s, "${1}")
	s = diagBareUserinfoRe.ReplaceAllString(s, "${2}")
	s = diagHostPortCredsRe.ReplaceAllString(s, "${1}REDACTED:REDACTED")
	s = diagWebhookRe.ReplaceAllString(s, "REDACTED")
	s = diagJWTRe.ReplaceAllString(s, "REDACTED")
	s = diagJSONSecretRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := diagJSONSecretRe.FindStringSubmatch(m)
		if len(sub) == 3 && diagIsStandinValue(sub[2], preserve) {
			return m
		}
		return sub[1] + `"REDACTED"`
	})
	s = diagSecretAssignRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := diagSecretAssignRe.FindStringSubmatch(m)
		if len(sub) == 4 && diagIsStandinValue(sub[3], preserve) {
			return m
		}
		return sub[1] + sub[2] + "REDACTED"
	})
	s = diagStoredCurrentRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := diagStoredCurrentRe.FindStringSubmatch(m)
		if len(sub) == 4 && diagIsStandinValue(sub[3], preserve) {
			return m
		}
		return sub[1] + sub[2] + "REDACTED"
	})
	// Every standalone id shape, in whatever words surround it: the
	// "renewal of <id> deferred:" line carries a client id with no
	// "identity" or "client_id" beside it, and an instance id is
	// logged as instance_id: <id>. Context-keyed matchers alone miss
	// both.
	s = diagReplaceIdShapesHosts(s, "REDACTED", hosts)
	s = diagIdentityRe.ReplaceAllString(s, "${1}REDACTED")
	s = diagClientIDSpaceRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := diagClientIDSpaceRe.FindStringSubmatch(m)
		if len(sub) == 3 && diagIsStandinValue(sub[2], preserve) {
			return m
		}
		return sub[1] + "REDACTED"
	})
	s = diagBearerRe.ReplaceAllStringFunc(s, func(m string) string {
		if fields := strings.Fields(m); len(fields) == 2 && diagIsStandinValue(fields[1], preserve) {
			return m
		}
		return "Bearer REDACTED"
	})
	s = diagParenUserRe.ReplaceAllStringFunc(s, func(m string) string {
		inner := ""
		if len(m) > len("(user )") {
			inner = strings.TrimSpace(m[len("(user ") : len(m)-1])
		}
		if diagIsStandinValue(inner, preserve) {
			return m
		}
		return "(user REDACTED)"
	})
	s = diagUserAssignRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := diagUserAssignRe.FindStringSubmatch(m)
		if len(sub) == 4 && diagIsStandinValue(sub[3], preserve) {
			return m
		}
		return sub[1] + "REDACTED"
	})
	s = diagBareUsernameRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := diagBareUsernameRe.FindStringSubmatch(m)
		if len(sub) == 3 && diagIsStandinValue(sub[2], preserve) {
			return m
		}
		if len(sub) == 3 {
			return sub[1] + "REDACTED"
		}
		return "user REDACTED"
	})
	return s
}

// diagIsSecretKey reports whether a settings key names credential
// material, so its whole value is redacted rather than scrubbed piece
// by piece (a bare token value has no key context for the scrubber).
func diagIsSecretKey(key string) bool {
	k := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(key))
	for _, frag := range []string{"password", "passwd", "pwd", "token", "secret", "apikey", "accesskey", "clientid", "networkid"} {
		if strings.Contains(k, frag) {
			return true
		}
	}
	return false
}

// diagTailLines keeps the last n lines of r with bounded memory: at
// most n lines, each stored up to maxLine bytes even when the source
// line is far longer.
func diagTailLines(r io.Reader, n int) (string, error) {
	br := bufio.NewReaderSize(r, 32<<10)
	var lines []string
	for {
		var line []byte
		truncated := false
		var endErr error
		for {
			frag, err := br.ReadSlice('\n')
			if !truncated && len(frag) > 0 {
				room := diagToolMaxLine - len(line)
				if room > 0 {
					if len(frag) <= room {
						line = append(line, frag...)
					} else {
						line = append(line, frag[:room]...)
						truncated = true
					}
				} else {
					truncated = true
				}
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			endErr = err
			break
		}
		text := strings.TrimRight(string(line), "\r\n")
		if truncated {
			text += " [truncated]"
		}
		if text != "" || len(line) > 0 {
			lines = append(lines, text)
			if len(lines) > n {
				copy(lines, lines[1:])
				lines = lines[:len(lines)-1]
			}
		}
		if endErr != nil {
			if endErr == io.EOF {
				break
			}
			return "", endErr
		}
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// diagOpenLogFile opens a log with the caller's own rights.
func diagOpenLogFile(path string) (*os.File, error) {
	// Refuse non-regular files before opening: a planted FIFO would
	// block the open forever with no writer. A symlink is fine when
	// its target is regular (a running provider's /proc/<pid>/fd/1
	// log source is exactly that).
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		fi, err = os.Stat(path)
		if err != nil {
			return nil, err
		}
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return os.Open(path)
}

func diagTailFile(path string, n int) (string, error) {
	f, err := diagOpenLogFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return diagTailLines(f, n)
}

// diagLogOpener opens the log files of one provider. Without root it uses the
// caller's own rights. As root it uses the rights of the account that owns the
// state directory, because that account receives the bundle: the provider can
// put any link at a log path it controls.
type diagLogOpener struct {
	root  bool
	state *stateDirHandle // nil when the state directory could not be opened
}

func newDiagLogOpener(p Provider) *diagLogOpener {
	o := &diagLogOpener{root: diagToolIsRoot()}
	if o.root && p.StateDir != "" {
		if h, err := openDiagState(p); err == nil {
			o.state = h
		}
	}
	return o
}

func (o *diagLogOpener) Close() {
	if o.state != nil {
		o.state.Close()
	}
}

// tail returns the last lines of the file open returns for the root case, or
// of path when the tool runs without root.
func (o *diagLogOpener) tail(path string, open func(account *stateDirHandle) (*os.File, error)) (string, error) {
	if !o.root {
		return diagTailFile(path, diagToolLogLines)
	}
	if o.state == nil {
		return "", fmt.Errorf("the provider account is not known, so %s is not read as root", path)
	}
	f, err := open(o.state)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return diagTailLines(f, diagToolLogLines)
}

// collectDiagLogs gathers recent log lines from the first source this
// user can actually read, scrubbed of credentials. The returned source
// names where the lines came from, or says none was readable.
func collectDiagLogs(p Provider) (string, string) {
	var tried []string
	logs := newDiagLogOpener(p)
	defer logs.Close()
	// RAM log and plain log files first: no subprocess, no journal
	// permissions involved.
	type logFile struct {
		path string
		open func(account *stateDirHandle) (*os.File, error)
	}
	byPath := func(path string) logFile {
		return logFile{path, func(account *stateDirHandle) (*os.File, error) {
			return diagOpenLogForAccount(path, account)
		}}
	}
	var files []logFile
	for _, path := range ramLogPathsFor(p) {
		files = append(files, byPath(path))
	}
	if p.StateDir != "" {
		files = append(files, logFile{filepath.Join(p.StateDir, "provider.log"), func(state *stateDirHandle) (*os.File, error) {
			return state.openReadable("provider.log")
		}})
	}
	if p.Supervisor == "openrc" || providerSupervisedByOpenRCFn(p) {
		stdout, stderr := openrcServiceLogPaths()
		files = append(files, byPath(stdout), byPath(stderr))
	}
	for _, file := range files {
		tried = append(tried, file.path)
		text, err := logs.tail(file.path, file.open)
		if err == nil && strings.TrimSpace(text) != "" {
			return diagScrubText(text), file.path
		}
	}
	// A running unitless provider's own output fd, when it is a file.
	if p.Unit == "" && p.Running && p.PID > 0 && runtime.GOOS != "windows" {
		fdPath := fmt.Sprintf("/proc/%d/fd/1", p.PID)
		tried = append(tried, fdPath)
		if fi, err := os.Stat(fdPath); err == nil && fi.Mode().IsRegular() {
			// Opening /proc/<pid>/fd/1 of another user's process needs
			// permission we may not have; failure just moves on.
			text, err := logs.tail(fdPath, func(account *stateDirHandle) (*os.File, error) {
				return diagOpenOutputForAccount(fdPath, account)
			})
			if err == nil && strings.TrimSpace(text) != "" {
				return diagScrubText(text), fdPath
			}
		}
	}
	// The journal, for unit providers. Bounded and low priority: this
	// collection runs while somebody is already debugging a sick box.
	if p.Unit != "" {
		if text, err := diagJournalTail(p, diagToolLogLines); err == nil && strings.TrimSpace(text) != "" {
			return diagScrubText(text), "journalctl (" + p.Unit + ")"
		}
		tried = append(tried, "journalctl "+p.Unit)
	}
	return "", "no readable log source (tried: " + strings.Join(tried, ", ") + ")"
}

func diagJournalTail(p Provider, lines int) (string, error) {
	args := journalctlArgs(p)
	filtered := args[:0]
	for _, a := range args {
		if a != "-f" {
			filtered = append(filtered, a)
		}
	}
	filtered = append(filtered, "-n", strconv.Itoa(lines), "--no-pager", "-o", "short-iso")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var argv []string
	if _, err := exec.LookPath("nice"); err == nil {
		argv = append([]string{"nice", "-n", "10"}, filtered...)
	} else {
		argv = filtered
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	// Tail while streaming so journal output stays bounded in memory
	// however much the journal hands back.
	text, terr := diagTailLines(stdout, lines)
	werr := cmd.Wait()
	if terr != nil {
		return "", terr
	}
	if werr != nil {
		return "", werr
	}
	// Journal output is already bounded by -n; the tail above bounds
	// it again in the bundle.
	return text, nil
}

// diagHostText renders host facts this tool can read without root:
// load, memory and swap from /proc, plus the provider process figures
// when a pid is known. Unavailable fields print as not available.
func diagHostText(p Provider) string {
	var b strings.Builder
	fmt.Fprintf(&b, "hostname: %s\n", blankOr(osHostname(), "not available"))
	fmt.Fprintf(&b, "os: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&b, "collected at: %s\n", time.Now().UTC().Format(time.RFC3339))
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		fmt.Fprintf(&b, "load average: %s\n", strings.TrimSpace(string(data)))
	} else {
		fmt.Fprintf(&b, "load average: not available (%v)\n", err)
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		want := map[string]bool{"MemTotal:": true, "MemAvailable:": true, "SwapTotal:": true, "SwapFree:": true}
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && want[f[0]] {
				fmt.Fprintf(&b, "%s %s %s\n", f[0], f[1], f[2])
			}
		}
	} else {
		fmt.Fprintf(&b, "memory: not available (%v)\n", err)
	}
	if p.PID > 0 && runtime.GOOS != "windows" {
		fmt.Fprintf(&b, "provider pid: %d\n", p.PID)
		if entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", p.PID)); err == nil {
			fmt.Fprintf(&b, "provider open fds: %d\n", len(entries))
		} else {
			fmt.Fprintf(&b, "provider open fds: not readable (%v)\n", err)
		}
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/limits", p.PID)); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "Max open files") {
					fmt.Fprintf(&b, "provider fd limit: %s\n", strings.Join(strings.Fields(line)[1:], " "))
				}
			}
		}
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", p.PID)); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				for _, key := range []string{"VmRSS:", "Threads:", "VmSwap:"} {
					if strings.HasPrefix(line, key) {
						fmt.Fprintf(&b, "provider %s %s\n", key, strings.Join(strings.Fields(line)[1:], " "))
					}
				}
			}
		}
	}
	return b.String()
}

func osHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

func blankOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// diagSettingsFilesText renders the saved settings this tool can read
// from the state directory: provider_state.json (what the provider
// persisted) and pending_overrides.json (queued for the next start).
// Values are scrubbed. This is the stuck-provider stand-in for the
// live effective settings in settings.txt.
func diagSettingsFilesText(p Provider) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# saved settings read from %s (the provider did not answer, so these are the on-disk values, not live ones)\n", p.StateDir)
	found := false
	state, err := openDiagState(p)
	if err != nil {
		fmt.Fprintf(&b, "\n(the state directory could not be opened: %v)\n", err)
		return b.String()
	}
	defer state.Close()
	if data, ok := diagReadSettingsJSON(state, "provider_state.json"); ok {
		var env struct {
			Values map[string]string `json:"values"`
		}
		values := map[string]string{}
		if json.Unmarshal(data, &env) == nil && len(env.Values) > 0 {
			values = env.Values
		} else {
			_ = json.Unmarshal(data, &values)
		}
		if len(values) > 0 {
			found = true
			keys := make([]string, 0, len(values))
			for k := range values {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			fmt.Fprintf(&b, "\nprovider_state.json settings:\n")
			for _, k := range keys {
				v := diagScrubText(strings.TrimSpace(values[k]))
				if diagIsSecretKey(k) {
					v = "REDACTED"
				}
				fmt.Fprintf(&b, "  %s = %s\n", k, v)
			}
		}
	}
	if data, ok := diagReadSettingsJSON(state, "pending_overrides.json"); ok {
		var ops []pendingOp
		if json.Unmarshal(data, &ops) == nil && len(ops) > 0 {
			found = true
			fmt.Fprintf(&b, "\npending_overrides.json (queued for next start):\n")
			for _, op := range ops {
				v := diagScrubText(strings.TrimSpace(op.Value))
				if diagIsSecretKey(op.Key) {
					v = "REDACTED"
				}
				fmt.Fprintf(&b, "  %s %s = %s\n", op.Op, op.Key, v)
			}
		}
	}
	if !found {
		fmt.Fprintf(&b, "\n(no saved settings file was readable)\n")
	}
	return b.String()
}

// diagReadSettingsJSON reads a saved-settings file under a hard size
// cap checked before any bytes are read, opened no-follow as a
// regular file. ok=false means unreadable or over the cap.
func diagReadSettingsJSON(state *stateDirHandle, name string) (data []byte, ok bool) {
	f, err := state.openReadable(name)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() > 1<<20 {
		return nil, false
	}
	data, err = io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, false
	}
	return data, true
}

func diagWriteFile0600(dir, name, body string) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(f, body); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// collectToolSideLogs writes the tool-collected logs into a healthy
// bundle (replacing the provider's own logs.txt when the tool got a
// better source) plus a tool-notes.txt saying where they came from.
// Failures are notes, never errors: the bundle is already complete.
func collectToolSideLogs(p Provider, bundleDir string) []string {
	text, source := diagLogsFn(p)
	var notes []string
	notesFile := "tool-notes.txt\ncollected by urnet-tools at " + time.Now().UTC().Format(time.RFC3339) + "\n"
	if strings.TrimSpace(text) == "" {
		notesFile += "logs: " + source + "\n"
		notes = append(notes, "tool could not read provider logs ("+source+"); the bundle keeps whatever the provider included")
	} else {
		logsPath := filepath.Join(bundleDir, "logs.txt")
		body := "Source: " + source + "\n" + text
		if err := diagWriteViaTemp(bundleDir, logsPath, body); err != nil {
			notesFile += "logs: could not replace logs.txt (" + err.Error() + ")\n"
			notes = append(notes, "tool collected logs from "+source+" but could not write them into the bundle ("+err.Error()+")")
		} else {
			notesFile += "logs: " + source + " (replaces the provider's own logs.txt when present)\n"
			if cerr := diagChownPathToOwner(bundleDir, logsPath); cerr != nil {
				notes = append(notes, "tool collected logs from "+source+" but could not hand logs.txt to the bundle owner ("+cerr.Error()+")")
			}
		}
	}
	if err := diagWriteFile0600(bundleDir, "tool-notes.txt", notesFile); err != nil {
		notes = append(notes, "could not write tool-notes.txt into the bundle ("+err.Error()+")")
	} else if cerr := diagChownPathToOwner(bundleDir, filepath.Join(bundleDir, "tool-notes.txt")); cerr != nil {
		notes = append(notes, "could not hand tool-notes.txt to the bundle owner ("+cerr.Error()+")")
	}
	return notes
}

// diagChownPathToOwner hands path (file or directory) to the owner
// of ownerDir when running as root, so a root-run diag never leaves
// root-owned directories or files in the provider's state directory
// that would lock the provider user out of later captures. Without
// root it is a no-op: the invoker owns what it creates. Fd-based
// chown (chownFdLikeStateOwner) avoids a swappable pathname lookup
// between open and chown.
func diagChownPathToOwner(ownerDir, path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return chownFdLikeStateOwner(ownerDir, int(f.Fd()))
}

// diagChownFdToOwner is diagChownPathToOwner for an already-open fd.
func diagChownFdToOwner(ownerDir string, fd int) error {
	if os.Geteuid() != 0 {
		return nil
	}
	return chownFdLikeStateOwner(ownerDir, fd)
}

// diagWriteViaTemp writes body to a temp file in dir (exclusive,
// unpredictable name, 0600) and renames it onto target. A planted
// symlink at a predictable temp path can never redirect the write,
// and the rename replaces a symlink at target itself, not its target.
func diagWriteViaTemp(dir, target, body string) error {
	tmp, err := os.CreateTemp(dir, ".diag-write-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := io.WriteString(tmp, body)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmpName)
		return werr
	}
	if err := os.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

var diagStuckMissing = []string{
	"heap profile (heap.pb.gz)",
	"goroutine stacks (goroutine.txt)",
	"CPU profile (cpu.pb.gz)",
	"live proxy counts, top error reasons and the health verdict inputs",
	"live extender reading (including who holds tcp 443 right now)",
	"live effective settings (the saved settings files are included instead)",
	"metrics snapshot",
	"restart and update history from the live process",
}

// collectStuckDiag is the stuck-provider path: the control socket did
// not answer (or the provider is not running), so the tool collects
// what it can reach itself and says what is missing. Nothing is
// signalled and nothing is restarted.
func collectStuckDiag(p Provider, opts diagOptions, reason string, out, progress io.Writer) error {
	label := providerLabel(p)
	stamp := time.Now().UTC().Format("20060102T150405Z")
	root := filepath.Join(p.StateDir, "diag")
	dir := filepath.Join(root, stamp+"-stuck")
	// chownOwner is set only when the bundle lands in the state
	// directory: everything created there is handed to the state
	// dir owner (below), so a root-run collection cannot lock the
	// provider user out of <state>/diag for later captures.
	chownOwner := ""
	if err := os.MkdirAll(root, 0o700); err != nil {
		// The state dir may belong to the provider user. Fall back to a
		// bundle in the working directory rather than failing outright.
		dir = filepath.Join(".", "diag-stuck-"+stamp)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("provider %s did not answer (%s), and a stuck-provider bundle could not be created either (%v). Check `urnet-tools status` and run diag again as the provider user", label, reason, err)
		}
	} else {
		chownOwner = p.StateDir
		if err := diagChownPathToOwner(p.StateDir, root); err != nil {
			return fmt.Errorf("provider %s did not answer (%s), and the diagnostic directory %s was created but could not be handed to the owner of %s (%v). Fix the ownership of the state directory so the user the provider runs as owns it, then run diag again", label, reason, root, p.StateDir, err)
		}
		// A second stuck collection in the same second gets a suffix
		// rather than failing over a name claim.
		claimed := false
		for i := 0; i < 10; i++ {
			candidate := dir
			if i > 0 {
				candidate = fmt.Sprintf("%s-%d", dir, i+1)
			}
			err := os.Mkdir(candidate, 0o700)
			if err == nil {
				if cerr := diagChownPathToOwner(p.StateDir, candidate); cerr != nil {
					return fmt.Errorf("provider %s did not answer (%s), and the stuck-provider bundle dir %s was created but could not be handed to the owner of %s (%v). Fix the ownership of the state directory so the user the provider runs as owns it, then run diag again", label, reason, candidate, p.StateDir, cerr)
				}
				dir = candidate
				claimed = true
				break
			}
			if !os.IsExist(err) {
				return fmt.Errorf("provider %s did not answer (%s), and the stuck-provider bundle dir %s could not be created (%v)", label, reason, candidate, err)
			}
		}
		if !claimed {
			return fmt.Errorf("provider %s did not answer (%s), and every stuck-provider bundle name near %s already exists", label, reason, dir)
		}
	}

	// The provider did not answer, so vitals history comes from its
	// segment files. Read before the summary is built so the
	// summary can carry the section and the missing list can say
	// when no segment was readable.
	vitalsText, vitalsOK := diagVitalsHistoryText(p, "", false)
	missing := append([]string{}, diagStuckMissing...)
	if !vitalsOK {
		missing = append(missing, "vitals history (last 24 hours; no readable segment files)")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "PROVIDER DIAGNOSTIC BUNDLE %s (UTC, stuck-provider collection)\n", stamp)
	fmt.Fprintf(&b, "Provider: %s\n", label)
	if p.Version != "" {
		fmt.Fprintf(&b, "Provider version (from discovery): %s\n", p.Version)
	}
	if p.Binary != "" {
		fmt.Fprintf(&b, "Provider binary: %s\n", p.Binary)
	}
	fmt.Fprintf(&b, "\nVERDICT\n")
	fmt.Fprintf(&b, "  unknown: %s.\n", reason)
	fmt.Fprintf(&b, "  urnet-tools collected what it can reach itself (logs, host facts, saved settings). The live items below are missing.\n")
	fmt.Fprintf(&b, "\nMISSING (the provider did not answer, so these were not captured)\n")
	for _, m := range missing {
		fmt.Fprintf(&b, "  - %s\n", m)
	}
	fmt.Fprintf(&b, "\nWHAT IS HERE\n")
	fmt.Fprintf(&b, "  summary.txt   this file\n")
	fmt.Fprintf(&b, "  logs.txt      recent log lines, credentials removed (see tool-notes.txt for the source)\n")
	fmt.Fprintf(&b, "  host.txt      host facts and provider process figures, read without root\n")
	fmt.Fprintf(&b, "  settings.txt  saved settings from the state directory, credentials removed\n")
	if vitalsOK {
		fmt.Fprintf(&b, "  vitals.txt    vitals history for the last 24 hours, from the segment files\n")
	}
	fmt.Fprintf(&b, "  tool-notes.txt how this bundle was collected and what was tried\n")
	if vitalsOK {
		fmt.Fprintf(&b, "\nVITALS\n")
		b.WriteString(vitalsText)
	}
	fmt.Fprintf(&b, "\nNEXT\n")
	fmt.Fprintf(&b, "  Check `urnet-tools status`. If the provider is running but its socket does not answer, that is itself the finding worth reporting with this bundle.\n")
	fmt.Fprintf(&b, "  No signal was sent and nothing was restarted by this collection.\n")

	logText, logSource := diagLogsFn(p)
	toolNotes := "tool-notes.txt\ncollected by urnet-tools (stuck-provider collection) at " + time.Now().UTC().Format(time.RFC3339) + "\n"
	toolNotes += "reason: " + reason + "\n"
	toolNotes += "logs: " + logSource + "\n"
	toolNotes += "host: /proc (load, meminfo) and /proc/<pid> when readable\n"
	toolNotes += "settings: provider_state.json and pending_overrides.json from the state directory\n"
	if vitalsOK {
		toolNotes += "vitals: last-24-hours summary read from the vitals segment files in the state directory\n"
	} else {
		toolNotes += "vitals: no readable vitals segment files in the state directory\n"
	}

	bundleFiles := map[string]string{
		"summary.txt":    b.String(),
		"logs.txt":       logText,
		"host.txt":       diagHostText(p),
		"settings.txt":   diagSettingsFilesText(p),
		"tool-notes.txt": toolNotes,
	}
	if vitalsOK {
		bundleFiles["vitals.txt"] = vitalsText
	}
	for name, body := range bundleFiles {
		if name == "logs.txt" && strings.TrimSpace(body) == "" {
			body = "No readable log lines were found. Source tried: " + logSource + "\n"
		}
		if err := diagWriteFile0600(dir, name, body); err != nil {
			return fmt.Errorf("provider %s did not answer (%s); the stuck-provider bundle at %s is incomplete: writing %s failed (%v)", label, reason, dir, name, err)
		}
		if chownOwner != "" {
			if cerr := diagChownPathToOwner(chownOwner, filepath.Join(dir, name)); cerr != nil {
				return fmt.Errorf("provider %s did not answer (%s); the stuck-provider bundle at %s is incomplete: handing %s to the owner of %s failed (%v). Fix the ownership of the state directory so the user the provider runs as owns it, then run diag again", label, reason, dir, name, chownOwner, cerr)
			}
		}
	}

	fmt.Fprintf(out, "Provider %s did not answer its control socket.\n", label)
	fmt.Fprintf(out, "  %s\n", reason)
	fmt.Fprintf(out, "Diagnostic bundle (collected by urnet-tools itself): %s\n", dir)
	stuckFiles := []string{"logs.txt", "host.txt", "settings.txt", "summary.txt", "tool-notes.txt"}
	if vitalsOK {
		stuckFiles = append(stuckFiles, "vitals.txt")
	}
	fmt.Fprintf(out, "  files: %s\n", strings.Join(stuckFiles, ", "))
	fmt.Fprintf(out, "  missing: %s\n", strings.Join(missing, "; "))
	if vitalsOK {
		fmt.Fprintf(out, "\n%s", vitalsText)
	}
	if strings.TrimSpace(logText) == "" {
		fmt.Fprintf(out, "  note: no readable log lines (%s)\n", logSource)
	}
	if opts.share {
		archive, serr := buildShareArchive(dir)
		if serr != nil {
			return fmt.Errorf("%w\n(the stuck-provider bundle at %s is complete; only the share archive failed)", serr, dir)
		}
		fmt.Fprintf(out, "Share archive: %s\n", archive)
		fmt.Fprintf(out, "  safe to send: secrets removed, proxy addresses kept, this server's own addresses replaced.\n")
	} else {
		fmt.Fprintf(out, "Read summary.txt first. For a copy that is safe to send, run `urnet-tools diag --share`.\n")
	}
	return nil
}
