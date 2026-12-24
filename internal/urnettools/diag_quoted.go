package urnettools

import (
	"regexp"
	"strings"
)

// diagNumberRe matches an unquoted number value at the start of a string.
var diagNumberRe = regexp.MustCompile(`^-?\d+(?:\.\d+)?`)

// diagQuotedEnd returns the index after the quoted string that starts at
// s[i], and false when no quoted string starts there. The opening quote may
// carry backslashes, as it does in JSON that was itself quoted. With n of
// them, the closing quote follows a run of backslashes that is n modulo
// 2n+2, and a run that is 2n+1 modulo 2n+2 is a quote inside the value. A
// string that was cut off ends at the line end, or before the quote of an
// outer level.
func diagQuotedEnd(s string, i int) (int, bool) {
	n := 0
	for i+n < len(s) && s[i+n] == '\\' {
		n++
	}
	j := i + n
	if j >= len(s) || (s[j] != '"' && s[j] != '\'') {
		return i, false
	}
	quote := s[j]
	period := 2*n + 2
	run := 0
	for j++; j < len(s); j++ {
		switch s[j] {
		case '\\':
			run++
			continue
		case '\n':
			return j, true
		case quote:
			switch run % period {
			case n:
				return j + 1, true
			case period - 1:
			default:
				return j - run, true
			}
		}
		run = 0
	}
	return len(s), true
}

// diagQuotedRedaction is the replacement for the value at s[at] after the JSON
// key matched by key. It keeps the value's quote and escape level, or the
// key's for a bare number, so a pair inside an outer string stays inside it.
func diagQuotedRedaction(key, s string, at int) string {
	quote := func(s string) string {
		n := 0
		for n < len(s) && s[n] == '\\' {
			n++
		}
		if n < len(s) && (s[n] == '"' || s[n] == '\'') {
			return s[:n+1]
		}
		return ""
	}
	q := quote(s[at:])
	if q == "" {
		q = quote(key)
	}
	return q + "REDACTED" + q
}

// diagReplaceValues rewrites the value that follows each match of keyRe.
// redact is given the start of a value and returns the replacement and the
// end of what it replaces. An end at the start leaves the text as it is.
func diagReplaceValues(s string, keyRe *regexp.Regexp, redact func(match string, at int) (string, int)) string {
	var b strings.Builder
	last := 0
	for _, loc := range keyRe.FindAllStringIndex(s, -1) {
		// A key found inside a value that is already gone is skipped.
		if loc[0] < last {
			continue
		}
		repl, end := redact(s[loc[0]:loc[1]], loc[1])
		if end <= loc[1] {
			continue
		}
		b.WriteString(s[last:loc[1]])
		b.WriteString(repl)
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// diagOpensList reports whether the matched key is followed by the opening of
// a list.
func diagOpensList(key string) bool {
	key = strings.TrimRight(key, " \t\r\n")
	return strings.HasSuffix(key, "[") || strings.HasSuffix(key, "{")
}

// diagSecretValueEnd returns the end of a JSON secret value: a quoted string
// or a number.
func diagSecretValueEnd(s string, at int) int {
	if end, ok := diagQuotedEnd(s, at); ok {
		return end
	}
	return at + len(diagNumberRe.FindString(s[at:]))
}

// diagAssignedValueEnd returns the end of the value after "key=". A quoted
// value, escaped or not, is taken whole, spaces included.
func diagAssignedValueEnd(s string, at int) int {
	if end, ok := diagQuotedEnd(s, at); ok {
		return end
	}
	return at + len(diagBareSecretRe.FindString(s[at:]))
}
