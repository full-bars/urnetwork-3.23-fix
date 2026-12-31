package urnettools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/urfoundation/sn/ss58"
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
	// A quoted key that contains a secret word, also inside JSON that was
	// itself quoted. diagSecretValueEnd reads the value after it.
	diagJSONSecretRe   = regexp.MustCompile(`(?i)\\*["'](?:[A-Za-z0-9_.-]*(?:password|passwd|pwd|token|secret|api[_-]?key|access[_-]?key|client[_-]?id|network[_-]?id)[A-Za-z0-9_.-]*|username|user)\\*["']\s*:\s*`)
	diagSecretAssignRe = regexp.MustCompile(`(?i)\b([A-Za-z0-9_-]*(?:password|passwd|pwd|token|secret|api[_-]?key|access[_-]?key|client[_-]?id|network[_-]?id)[A-Za-z0-9_-]*)(\s*[:=]\s*)`)
	// diagBareSecretRe is a value with no quotes around it.
	diagBareSecretRe    = regexp.MustCompile(`^[^\s,;]+`)
	diagStoredCurrentRe = regexp.MustCompile(`(?i)\b(stored|current)(\s*=\s*)("[^"]*"|'[^']*'|[^\s,;()]+)`)
	diagIdentityRe      = regexp.MustCompile(`(?i)(\bidentity\s+(?:via\s+renewal:\s*)?)([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)
	diagClientIDSpaceRe = regexp.MustCompile(`(?i)\b(client[_-]?id\s+)("[^"]*"|'[^']*'|[A-Za-z0-9._-]*\d[A-Za-z0-9._-]*)`)
	diagBearerRe        = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=\-]+`)
	// The key of an authorization header, printed as a header line, in JSON
	// or as a Go map. diagRedactAuthHeaders reads the whole value after it,
	// whatever its scheme. A quoted value stops at its closing quote so JSON
	// after it stays; a bracketed value (a printed map) stops at the closing
	// bracket.
	diagAuthHeaderRe = regexp.MustCompile(`(?i)[A-Za-z0-9_-]*authorization\\*["']?[ 	]*[:=][ 	]*(?:(?:\[\]string\{|\[)\s*)?`)
	// What stands between two elements of a quoted list.
	diagListSepRe = regexp.MustCompile(`^\s*,\s*`)
	// An authorization value that is not quoted.
	diagBareValueRe    = regexp.MustCompile(`^[^\]\r\n]+`)
	diagBasicRe        = regexp.MustCompile(`(?i)\b(Basic[ \t]+)([A-Za-z0-9+/_-]{4,})={0,2}`)
	diagParenUserRe    = regexp.MustCompile(`\(user [^)]+\)`)
	diagUserAssignRe   = regexp.MustCompile(`(?i)\b(user(name)?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)
	diagBareUsernameRe = regexp.MustCompile(`\b(user\s+)([A-Za-z0-9._-]*\d[A-Za-z0-9._-]*)`)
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
	return preserve[strings.Trim(value, `\"'`)]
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
	s = diagReplaceValues(s, diagJSONSecretRe, func(key string, at int) (string, int) {
		end := diagSecretValueEnd(s, at)
		if diagIsStandinValue(s[at:end], preserve) {
			return "", at
		}
		return diagQuotedRedaction(key, s, at), end
	})
	s = diagReplaceValues(s, diagSecretAssignRe, func(_ string, at int) (string, int) {
		end := diagAssignedValueEnd(s, at)
		if diagIsStandinValue(s[at:end], preserve) {
			return "", at
		}
		return "REDACTED", end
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
	s = diagRedactAuthHeaders(s, preserve)
	s = diagRedactBasic(s)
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
	// Bittensor SS58 addresses (prefix 42, checksum-verified so normal text is untouched).
	s = diagSS58CandidateRe.ReplaceAllStringFunc(s, func(m string) string {
		if _, err := ss58.DecodeWithPrefix(m, 42); err == nil {
			return "REDACTED"
		}
		return m
	})
	return s
}

var diagSS58CandidateRe = regexp.MustCompile(`\b5[1-9A-HJ-NP-Za-km-z]{46,47}\b`)

// diagRedactBasic removes Basic credentials that stand without a header name.
// They are base64 of "user:password", which tells them from the word "basic"
// in a sentence.
func diagRedactBasic(s string) string {
	return diagBasicRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := diagBasicRe.FindStringSubmatch(m)
		value := strings.NewReplacer("-", "+", "_", "/").Replace(sub[2])
		if len(value)%4 == 1 {
			value = value[:len(value)-1] // cut off inside a group
		}
		raw, err := base64.RawStdEncoding.DecodeString(value)
		if err != nil || !bytes.ContainsRune(raw, ':') {
			return m
		}
		return sub[1] + "REDACTED"
	})
}

// diagRedactAuthHeaders replaces the value of each authorization header.
func diagRedactAuthHeaders(s string, preserve map[string]bool) string {
	return diagReplaceValues(s, diagAuthHeaderRe, func(key string, at int) (string, int) {
		end, ok := diagQuotedEnd(s, at)
		if !ok {
			end = at + len(diagBareValueRe.FindString(s[at:]))
		}
		if end == at {
			return "", at
		}
		value := s[at:end]
		out := diagRedactAuthValue(value, preserve)
		// Every further element of a quoted list is a credential too.
		for ok && diagOpensList(key) {
			sep := diagListSepRe.FindString(s[end:])
			next, more := diagQuotedEnd(s, end+len(sep))
			if sep == "" || !more {
				break
			}
			value = s[end+len(sep) : next]
			out += sep + diagRedactAuthValue(value, preserve)
			end = next
		}
		return out, end
	})
}

// diagRedactAuthValue replaces one authorization header value with REDACTED.
// A known scheme word stays, and a quote around the value is kept so the text
// after a JSON value stays readable.
func diagRedactAuthValue(rest string, preserve map[string]bool) string {
	open := ""
	if len(rest) > 0 && (rest[0] == '"' || rest[0] == '\'') {
		open = rest[:1]
		rest = rest[1:]
	} else if len(rest) > 1 && rest[0] == '\\' {
		i := 0
		for i < len(rest) && rest[i] == '\\' {
			i++
		}
		if i < len(rest) && (rest[i] == '"' || rest[i] == '\'') {
			open = rest[:i+1]
			rest = rest[i+1:]
		}
	}
	closeQuote := ""
	if open != "" && strings.HasSuffix(rest, open) {
		closeQuote = open
		rest = rest[:len(rest)-len(open)]
	}
	scheme := ""
	lower := strings.ToLower(rest)
	for _, name := range []string{"basic", "bearer", "negotiate", "ntlm", "token", "apikey"} {
		if strings.HasPrefix(lower, name) && len(rest) > len(name) && (rest[len(name)] == ' ' || rest[len(name)] == '	') {
			j := len(name)
			for j < len(rest) && (rest[j] == ' ' || rest[j] == '	') {
				j++
			}
			scheme = rest[:j]
			rest = rest[j:]
			break
		}
	}
	if preserve != nil && diagIsStandinValue(rest, preserve) {
		return open + scheme + rest + closeQuote
	}
	if open != "" && closeQuote == "" {
		closeQuote = open
	}
	return open + scheme + "REDACTED" + closeQuote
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

// diagTailBudget bounds how much of a log file one diag reads. It is far more
// than the wanted lines need at a normal length, and it keeps the time to
// read a log of many gigabytes short.
var diagTailBudget int64 = 8 << 20

// diagTailLogFile returns the last n lines of a regular log file. It reads at
// most diagTailBudget bytes from the end of the file as it is now, and says so
// when that was too little for n lines.
func diagTailLogFile(f *os.File, n int) (string, error) {
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := fi.Size()
	start := max(0, size-diagTailBudget)
	br := bufio.NewReaderSize(io.NewSectionReader(f, start, size-start), 32<<10)
	if start > 0 {
		// The read starts inside a line. Drop that line: without its start,
		// the scrubber could not tell a secret in it.
		for {
			_, err := br.ReadSlice('\n')
			if err == nil || err == io.EOF {
				break
			}
			if err != bufio.ErrBufferFull {
				return "", err
			}
		}
	}
	lines, err := diagLastLines(br, n)
	if err != nil {
		return "", err
	}
	if start > 0 && len(lines) < n {
		note := fmt.Sprintf("[only the last %d KiB of this log were read, older lines were left out]", diagTailBudget>>10)
		lines = append([]string{note}, lines...)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// diagTailLines returns the last n lines of a stream, such as journal output.
func diagTailLines(r io.Reader, n int) (string, error) {
	lines, err := diagLastLines(bufio.NewReaderSize(r, 32<<10), n)
	if err != nil {
		return "", err
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// diagLastLines keeps the last n lines of br with bounded memory: each line is
// stored up to diagToolMaxLine bytes even when the source line is far longer.
// The lines go into a ring, so a line costs the same however many are kept.
func diagLastLines(br *bufio.Reader, n int) ([]string, error) {
	var lines []string
	next := 0 // the oldest line, once the ring is full
	for {
		var line []byte
		truncated := false
		var endErr error
		for {
			frag, err := br.ReadSlice('\n')
			if !truncated && len(frag) > 0 {
				if room := diagToolMaxLine - len(line); len(frag) <= room {
					line = append(line, frag...)
				} else {
					line = append(line, frag[:room]...)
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
		if text != "" {
			if len(lines) < n {
				lines = append(lines, text)
			} else if n > 0 {
				lines[next] = text
				next = (next + 1) % n
			}
		}
		if endErr == io.EOF {
			return append(lines[next:len(lines):len(lines)], lines[:next]...), nil
		}
		if endErr != nil {
			return nil, endErr
		}
	}
}

// diagOpenLogFile opens a log with the caller's own rights.
func diagOpenLogFile(path string) (*os.File, error) {
	// Refuse non-regular files before opening: a planted FIFO would
	// block the open forever with no writer. A symlink is fine when
	// its target is regular (a running provider's /proc/<pid>/fd/1
	// log source is exactly that).
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func diagTailFile(path string, n int) (string, error) {
	f, err := diagOpenLogFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return diagTailLogFile(f, n)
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
	return diagTailLogFile(f, diagToolLogLines)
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

// diagSettingValue is a saved setting as the bundle shows it. A DoH url can
// carry an account id in its path, so only its host is kept. It mirrors
// controlLogValue in the provider; both are pinned by tests.
func diagSettingValue(key string, value string) string {
	// the country is the operator's location; a bundle gets sent to others
	if key == "connection_region" && !strings.EqualFold(value, "off") {
		return "(set)"
	}
	if key != "dns_servers" {
		return value
	}
	entries := strings.Split(value, ",")
	for i, entry := range entries {
		entry = strings.TrimSpace(entry)
		if u, err := url.Parse(entry); err == nil && u.Scheme != "" && u.Host != "" {
			entry = u.Scheme + "://" + u.Host + "/..."
		} else if strings.ContainsAny(entry, "/?#@") {
			entry = "(not a DNS server)"
		}
		entries[i] = entry
	}
	return strings.Join(entries, ",")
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
				v := diagScrubText(diagSettingValue(k, strings.TrimSpace(values[k])))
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
				v := diagScrubText(diagSettingValue(op.Key, strings.TrimSpace(op.Value)))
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

// collectToolSideLogs writes the tool-collected logs into a healthy
// bundle (replacing the provider's own logs.txt when the tool got a
// better source) plus a tool-notes.txt saying where they came from.
// Failures are notes, never errors: the bundle is already complete.
func collectToolSideLogs(p Provider, bundle *stateDirHandle) []string {
	text, source := diagLogsFn(p)
	var notes []string
	notesFile := "tool-notes.txt\ncollected by urnet-tools at " + time.Now().UTC().Format(time.RFC3339) + "\n"
	if strings.TrimSpace(text) == "" {
		notesFile += "logs: " + source + "\n"
		notes = append(notes, "tool could not read provider logs ("+source+"); the bundle keeps whatever the provider included")
	} else {
		body := "Source: " + source + "\n" + text
		if err := diagReplaceFile(bundle, "logs.txt", body); err != nil {
			notesFile += "logs: could not replace logs.txt (" + err.Error() + ")\n"
			notes = append(notes, "tool collected logs from "+source+" but could not write them into the bundle ("+err.Error()+")")
		} else {
			notesFile += "logs: " + source + " (replaces the provider's own logs.txt when present)\n"
		}
	}
	if err := diagWriteNew(bundle, "tool-notes.txt", notesFile); err != nil {
		notes = append(notes, "could not write tool-notes.txt into the bundle ("+err.Error()+")")
	}
	return notes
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
	// Everything goes through the bundle's handles, which also hand each file
	// to the owner of the state directory: a root-run collection must not lock
	// the provider user out of <state>/diag for later captures.
	bundle, fallback, err := newStuckDiagBundle(p, stamp)
	if err != nil {
		return fmt.Errorf("provider %s did not answer (%s), and a stuck-provider bundle could not be created in %s (%v) or in the working directory (%v). Check `urnet-tools status` and run diag again as the provider user", label, reason, filepath.Join(p.StateDir, "diag"), fallback, err)
	}
	defer bundle.Close()
	dir := bundle.dir.Path()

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
		if err := diagWriteNew(bundle.dir, name, body); err != nil {
			return fmt.Errorf("provider %s did not answer (%s); the stuck-provider bundle at %s is incomplete: writing %s failed (%v). If the owner could not be set, fix the ownership of the state directory so the user the provider runs as owns it, then run diag again", label, reason, dir, name, err)
		}
	}

	fmt.Fprintf(out, "Provider %s did not answer its control socket.\n", label)
	fmt.Fprintf(out, "  %s\n", reason)
	fmt.Fprintf(out, "Diagnostic bundle (collected by urnet-tools itself): %s\n", dir)
	if fallback != nil {
		fmt.Fprintf(out, "  note: it is in the working directory, because this tool could not use %s (%v)\n", filepath.Join(p.StateDir, "diag"), fallback)
	}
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
		archive, serr := buildShareArchive(bundle)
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
