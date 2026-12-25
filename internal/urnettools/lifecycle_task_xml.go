package urnettools

import (
	"encoding/binary"
	"errors"
	"fmt"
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

// decodeTaskXML turns the bytes schtasks /query /xml prints into a string and
// returns an encoder that always writes UTF-16LE with a BOM and a matching
// UTF-16 XML header. Piped schtasks output often omits the BOM while keeping
// encoding="UTF-16" in the header; writing single bytes back causes schtasks
// /create /xml to reject the file. Without a BOM, bytes that are not valid
// UTF-8 cannot be decoded safely and are refused so the task stays untouched.
func decodeTaskXML(raw []byte) (string, func(string) []byte, error) {
	encodeUTF16LE := func(s string) []byte {
		normalized := xmlDeclEncodingRe.ReplaceAllString(s, `${1}UTF-16${2}`)
		return append([]byte{0xFF, 0xFE}, encodeUTF16(normalized, binary.LittleEndian)...)
	}
	switch {
	case len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE:
		return decodeUTF16(raw[2:], binary.LittleEndian), encodeUTF16LE, nil
	case len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF:
		return decodeUTF16(raw[2:], binary.BigEndian), encodeUTF16LE, nil
	default:
		if !utf8.Valid(raw) {
			return "", nil, errors.New("schtasks task xml has no byte order mark and is not valid UTF-8")
		}
		return string(raw), encodeUTF16LE, nil
	}
}

// validateTaskCommand refuses a decoded task whose command already carries
// lossy replacement characters that expectedBinary does not. A code-page
// conversion can turn a non-ASCII path into ? or U+FFFD, so importing the XML
// would replace a working task with one that cannot run.
func validateTaskCommand(taskXML, expectedBinary string) error {
	m := taskCommandRe.FindStringSubmatch(taskXML)
	if m == nil {
		return errors.New("task xml has no Command block")
	}
	for _, r := range m[1] {
		if (r == '?' || r == '\uFFFD') && !strings.ContainsRune(expectedBinary, r) {
			return fmt.Errorf("task command contains lossy character %q", r)
		}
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
