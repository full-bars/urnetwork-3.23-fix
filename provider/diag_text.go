package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect"
)

// Plain text evidence for a diag bundle: effective settings, one metrics
// snapshot, and recent log lines. Everything here is bounded in memory
// and scrubbed of credentials before it reaches disk: proxy addresses
// (host and port) stay visible, proxy user names and passwords do not.

const (
	diagLogLines   = 3000
	diagMaxLine    = 4096
	diagMetricsCap = 1 << 20
)

// diagScrubText removes credential material from a line of text while
// keeping proxy addresses. It is the provider side copy of the tool side
// scrub; the two must agree, and both are pinned by tests.
func diagScrubText(text string) string {
	s := text
	// Proxy userinfo in URLs and in bare user:pass@host:port forms.
	s = diagProxyUserinfoRe.ReplaceAllString(s, "${1}")
	s = diagBareUserinfoRe.ReplaceAllString(s, "${2}")
	// Bare host:port:user:password proxy entries.
	s = diagHostPortCredsRe.ReplaceAllString(s, "${1}REDACTED:REDACTED")
	// Webhook URLs carry a token in the path.
	s = diagWebhookRe.ReplaceAllString(s, "REDACTED")
	// JWTs.
	s = diagJWTRe.ReplaceAllString(s, "REDACTED")
	// JSON "key": "value" pairs for secret sounding keys.
	s = diagReplaceValues(s, diagJSONSecretRe, func(key string, at int) (string, int) {
		return diagQuotedRedaction(key, s, at), diagSecretValueEnd(s, at)
	})
	// key = value assignments for secret sounding keys.
	s = diagReplaceValues(s, diagSecretAssignRe, func(_ string, at int) (string, int) {
		return "REDACTED", diagAssignedValueEnd(s, at)
	})
	// stored=/current= values in the hot-restart mismatch line.
	s = diagStoredCurrentRe.ReplaceAllString(s, "${1}${2}REDACTED")
	// Every standalone id shape, in whatever words surround it: the
	// "renewal of <id> deferred:" line carries a client id with no
	// "identity" or "client_id" beside it, and an instance id is
	// logged as instance_id: <id>. Context-keyed matchers alone miss
	// both.
	s = diagReplaceIdShapes(s, "REDACTED")
	// Client ids logged after "identity" (renewed / salvaged / renewal of).
	s = diagIdentityRe.ReplaceAllString(s, "${1}REDACTED")
	// client_id <value> in invalid/stored log lines.
	s = diagClientIDSpaceRe.ReplaceAllString(s, "${1}REDACTED")
	// Bearer tokens.
	s = diagBearerRe.ReplaceAllString(s, "Bearer REDACTED")
	// Authorization headers, and Basic credentials without one.
	s = diagRedactAuthHeaders(s)
	s = diagRedactBasic(s)
	// "(user name)" from proxyKeyDisplay, and user= / username= forms.
	s = diagParenUserRe.ReplaceAllString(s, "(user REDACTED)")
	s = diagUserAssignRe.ReplaceAllString(s, "${1}REDACTED")
	// Bare "user <name-with-a-digit>" forms. Requiring a digit keeps
	// ordinary English ("the user provider runs as") intact.
	s = diagBareUsernameRe.ReplaceAllString(s, "${1}REDACTED")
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
func diagRedactAuthHeaders(s string) string {
	return diagReplaceValues(s, diagAuthHeaderRe, func(key string, at int) (string, int) {
		end, ok := diagQuotedEnd(s, at)
		if !ok {
			end = at + len(diagBareValueRe.FindString(s[at:]))
		}
		if end == at {
			return "", at
		}
		value := s[at:end]
		out := diagRedactAuthValue(value)
		// Every further element of a quoted list is a credential too.
		for ok && diagOpensList(key) {
			sep := diagListSepRe.FindString(s[end:])
			next, more := diagQuotedEnd(s, end+len(sep))
			if sep == "" || !more {
				break
			}
			value = s[end+len(sep) : next]
			out += sep + diagRedactAuthValue(value)
			end = next
		}
		return out, end
	})
}

// diagRedactAuthValue replaces one authorization header value with REDACTED.
// A known scheme word stays, and a quote around the value is kept so the text
// after a JSON value stays readable.
func diagRedactAuthValue(rest string) string {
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

// diagReplaceIdShapes replaces every standalone id shape in s with
// repl, whatever words surround it.
func diagReplaceIdShapes(s, repl string) string {
	locs := diagIdShapeRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		if !diagIdShapeFree(s, loc[0], loc[1]) {
			continue
		}
		b.WriteString(s[last:loc[0]])
		b.WriteString(repl)
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

// diagSettingsText renders every effective setting with its source.
// Values go through the scrubber, so a proxy URL keeps its host and
// port but not its credentials.
func diagSettingsText() string {
	if globalControlState == nil {
		return ""
	}
	snap := globalControlState.statusSnapshot()
	keys := make([]string, 0, len(snap))
	for k := range snap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "# effective settings at capture time (%d keys)\n", len(keys))
	for _, k := range keys {
		v := snap[k]
		val := strings.TrimSpace(v.Value)
		if val == "" {
			val = "(default)"
		} else if diagIsSecretKey(k) {
			val = "REDACTED"
		} else {
			val = diagScrubText(controlLogValue(k, val))
		}
		fmt.Fprintf(&b, "%s = %s  # source: %s\n", k, val, string(v.Meta.Source))
	}
	return b.String()
}

// diagCappedWriter is an http.ResponseWriter that retains at most
// capLeft bytes of body and discards (but counts) the rest, so the
// metrics snapshot stays memory-bounded however much the handler
// writes. Write always reports the full input consumed.
type diagCappedWriter struct {
	header   http.Header
	buf      bytes.Buffer
	capLeft  int
	overflow bool
}

func (w *diagCappedWriter) Header() http.Header { return w.header }

func (w *diagCappedWriter) WriteHeader(int) {}

func (w *diagCappedWriter) Flush() {}

func (w *diagCappedWriter) Write(p []byte) (int, error) {
	if w.capLeft > 0 {
		if len(p) > w.capLeft {
			w.buf.Write(p[:w.capLeft])
			w.capLeft = 0
			w.overflow = true
		} else {
			w.buf.Write(p)
			w.capLeft -= len(p)
		}
	} else {
		w.overflow = true
	}
	return len(p), nil
}

// diagMetricsText takes one snapshot of the Prometheus exposition the
// provider serves on /metrics, capped so a box with per-proxy series
// cannot make the bundle unbounded.
func diagMetricsText() string {
	w := &diagCappedWriter{header: make(http.Header), capLeft: diagMetricsCap}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	connect.PrometheusHandler().ServeHTTP(w, req)
	body := w.buf.String()
	if w.overflow {
		body += "\n# truncated at 1 MiB for the diag bundle\n"
	}
	return body
}

// diagLogText reads the recent lines of this process's own log files
// when they are plain files it can read: the RAM log, the shared RAM
// log, and provider.log next to the state. Journal output belongs to
// the init system and is collected by urnet-tools instead; the summary
// notes say so when nothing was readable here.
func diagLogText(stateDir string) (string, string, error) {
	var candidates []string
	if base := filepath.Base(os.Args[0]); base != "" && base != "." {
		candidates = append(candidates, "/dev/shm/"+base+".log")
	}
	candidates = append(candidates, "/dev/shm/urnetwork.log")
	if stateDir != "" {
		candidates = append(candidates, filepath.Join(stateDir, "provider.log"))
	}
	for _, path := range candidates {
		f, err := diagOpenRegularFile(path)
		if err != nil {
			continue
		}
		text, rerr := diagTailLogFile(f, diagLogLines)
		serr := f.Close()
		if rerr != nil {
			return "", path, rerr
		}
		if serr != nil {
			return "", path, serr
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		return diagScrubText(text), path, nil
	}
	return "", "", fmt.Errorf("no readable log file found (looked for %s)", strings.Join(candidates, ", "))
}

// diagOpenRegularFile opens a log file only when it is a regular
// file (following a symlink to one is fine), so a planted FIFO can
// never block the capture on open.
func diagOpenRegularFile(path string) (*os.File, error) {
	// Not blocking on open, then asking the open file what it is, leaves no
	// gap in which the path can be swapped for a FIFO.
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
// stored up to diagMaxLine bytes even when the source line is far longer.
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
				if room := diagMaxLine - len(line); len(frag) <= room {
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
