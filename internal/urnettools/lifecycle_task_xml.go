package urnettools

import (
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// schtasks /create /sc onlogon writes a task with the Task Scheduler defaults:
// ExecutionTimeLimit PT72H (the task is stopped after three days),
// DisallowStartIfOnBatteries and StopIfGoingOnBatteries true, and no
// RestartOnFailure rule. A provider started by that task therefore stops on
// battery and stays down after a crash until the next logon.
//
// schtasks /change cannot set those, so the task's XML is patched and imported
// again. Every replacement is idempotent: a task that already carries the
// wanted value is left alone.

var (
	executionTimeLimitRe = regexp.MustCompile(`<ExecutionTimeLimit>[^<]*</ExecutionTimeLimit>`)
	disallowBatteriesRe  = regexp.MustCompile(`<DisallowStartIfOnBatteries>[^<]*</DisallowStartIfOnBatteries>`)
	stopOnBatteriesRe    = regexp.MustCompile(`<StopIfGoingOnBatteries>[^<]*</StopIfGoingOnBatteries>`)
	xmlDeclEncodingRe    = regexp.MustCompile(`(<\?xml\b[^>]*\bencoding=["'])[^"']*(["'])`)
	taskCommandRe        = regexp.MustCompile(`<Command>([^<]*)</Command>`)
)

const (
	autoStartExecutionTimeLimit = "<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>"
	autoStartDisallowBatteries  = "<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>"
	autoStartStopOnBatteries    = "<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>"
	autoStartRestartOnFailure   = "<RestartOnFailure><Interval>PT1M</Interval><Count>999</Count></RestartOnFailure>"
)

// patchAutoStartTaskXML returns taskXML with the autostart settings applied.
func patchAutoStartTaskXML(taskXML string) (string, error) {
	if !strings.Contains(taskXML, "<Settings>") || !strings.Contains(taskXML, "</Settings>") {
		return "", errors.New("task xml has no Settings block")
	}
	out := taskXML
	if executionTimeLimitRe.MatchString(out) {
		out = executionTimeLimitRe.ReplaceAllString(out, autoStartExecutionTimeLimit)
	} else {
		out = strings.Replace(out, "</Settings>", autoStartExecutionTimeLimit+"</Settings>", 1)
	}
	if disallowBatteriesRe.MatchString(out) {
		out = disallowBatteriesRe.ReplaceAllString(out, autoStartDisallowBatteries)
	} else {
		out = strings.Replace(out, "</Settings>", autoStartDisallowBatteries+"</Settings>", 1)
	}
	if stopOnBatteriesRe.MatchString(out) {
		out = stopOnBatteriesRe.ReplaceAllString(out, autoStartStopOnBatteries)
	} else {
		out = strings.Replace(out, "</Settings>", autoStartStopOnBatteries+"</Settings>", 1)
	}
	if !strings.Contains(out, "<RestartOnFailure>") {
		// The Task Scheduler schema puts RestartOnFailure after Priority.
		if strings.Contains(out, "</Priority>") {
			out = strings.Replace(out, "</Priority>", "</Priority>"+autoStartRestartOnFailure, 1)
		} else {
			out = strings.Replace(out, "</Settings>", autoStartRestartOnFailure+"</Settings>", 1)
		}
	}
	return out, nil
}

// decodeTaskXML turns task XML bytes from a known encoding into a string and
// returns an encoder that always writes UTF-16LE with a single BOM and a
// matching UTF-16 XML header. The encoding is known only from a byte order
// mark (UTF-16LE, UTF-16BE, UTF-8) or from plain printable ASCII, which means
// the same in every Windows code page. A BOM-less stream from CP936, CP866 or
// CP1252 cannot be told apart from UTF-8 (their bytes can be valid UTF-8 that
// decodes to other characters), so it is refused and the existing task stays
// untouched. A leading BOM is consumed once; a second BOM is refused so it
// cannot reach the task XML as content.
func decodeTaskXML(raw []byte) (string, func(string) []byte, error) {
	encodeUTF16LE := func(s string) []byte {
		normalized := xmlDeclEncodingRe.ReplaceAllString(s, `${1}UTF-16${2}`)
		return append([]byte{0xFF, 0xFE}, encodeUTF16(normalized, binary.LittleEndian)...)
	}
	var text string
	switch {
	case len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE:
		text = decodeUTF16(raw[2:], binary.LittleEndian)
	case len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF:
		text = decodeUTF16(raw[2:], binary.BigEndian)
	case len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF:
		body := raw[3:]
		if !utf8.Valid(body) {
			return "", nil, errors.New("task xml has a UTF-8 byte order mark but is not valid UTF-8")
		}
		text = string(body)
	case isPlainASCII(raw):
		text = string(raw)
	default:
		return "", nil, errors.New("task xml has no byte order mark and is not plain ASCII; encoding unknown, leaving the existing task untouched")
	}
	if strings.HasPrefix(text, "\uFEFF") {
		return "", nil, errors.New("task xml starts with more than one byte order mark; leaving the existing task untouched")
	}
	return text, encodeUTF16LE, nil
}

// isPlainASCII reports whether raw holds only printable ASCII and whitespace.
// NUL and other control bytes are rejected so BOM-less UTF-16, which keeps a
// zero byte beside every ASCII character, is not mistaken for plain ASCII.
func isPlainASCII(raw []byte) bool {
	for _, b := range raw {
		switch {
		case b == '	' || b == '\n' || b == '\r':
		case b >= 0x20 && b <= 0x7E:
		default:
			return false
		}
	}
	return true
}

// validateTaskCommand refuses a decoded task whose command does not match the
// binary the task was created for. A code-page conversion can turn a
// non-ASCII path into ? or U+FFFD, and a wrong decode of a code page whose
// bytes are valid UTF-8 (CP936, CP866) changes the path without any lossy
// character; either way importing the XML would replace a working task with
// one that cannot run. Outer quotes are ignored and the comparison is
// case-insensitive like Windows paths; an empty expectedBinary skips it.
func validateTaskCommand(taskXML, expectedBinary string) error {
	m := taskCommandRe.FindStringSubmatch(taskXML)
	if m == nil {
		return errors.New("task xml has no Command block")
	}
	command := strings.TrimSpace(html.UnescapeString(m[1]))
	if len(command) >= 2 && command[0] == '"' && command[len(command)-1] == '"' {
		command = strings.TrimSpace(command[1 : len(command)-1])
	}
	for _, r := range command {
		if (r == '?' || r == '\uFFFD') && !strings.ContainsRune(expectedBinary, r) {
			return fmt.Errorf("task command contains lossy character %q", r)
		}
	}
	if expectedBinary != "" && !strings.EqualFold(command, expectedBinary) {
		return fmt.Errorf("task command %q does not match expected binary %q; leaving the existing task untouched", command, expectedBinary)
	}
	return nil
}

func decodeUTF16(raw []byte, order binary.ByteOrder) string {
	units := make([]uint16, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		units = append(units, order.Uint16(raw[i:i+2]))
	}
	return string(utf16.Decode(units))
}

func encodeUTF16(s string, order binary.ByteOrder) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, len(units)*2)
	for _, u := range units {
		var b [2]byte
		order.PutUint16(b[:], u)
		out = append(out, b[0], b[1])
	}
	return out
}
