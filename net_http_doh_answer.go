package connect

// net_http_doh_answer.go — what counts as a DoH server's answer.
//
// Now and then a server sends a body with the HTTP status of an answer that is none:
// a page, a cut message, or an answer to another question. Taken for one, it ended
// the lookup though another server had the answer, and the name did not open. So
// every body is looked at once, before anything reads it
// (dohQueryWire, dohQueryWireRaw and dohQueryJson). One that is no answer is that server's
// failure, as another HTTP status is, and the lookup goes on with the others.

import (
	"encoding/binary"
	"encoding/json"
	"net/netip"
	"slices"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
)

// How much of a DoH response body is read. A longer message is cut here, so its
// records are not asked for.
const maxDohResponseBytes = 64 << 10

// Whether response is a DNS message that answers query, a wire of dohQueryWire: a
// response with the query's one question, the name in any ASCII case (DNS 0x20), and
// with all the records it says it has. Any response code is an answer here, for the
// readers to judge; one that says neither what the name has nor that it does not exist
// may leave the question out, as some servers do with an error.
//
// The id is not looked at: over HTTPS the request already ties the two together.
// Whoever hands a raw answer on gives it the id of its own query (DnsResponseForQuery).
//
// Records of any type and in any section are the readers' to judge, too, and so are
// bytes past the message's end. The records are not asked for in a message that its
// server cut to a size (TC), which says itself that there is more, or in one as long
// as a body is read (maxDohResponseBytes). Both messages are read in place.
func dohResponseAnswers(response []byte, query []byte) bool {
	var p dnsmessage.Parser
	header, err := p.Start(response)
	if err != nil || !header.Response || header.OpCode != 0 {
		return false
	}
	switch binary.BigEndian.Uint16(response[4:6]) {
	case 1:
		if !dnsSameFirstQuestion(response, query) {
			return false
		}
	case 0:
		if header.RCode == dnsmessage.RCodeSuccess || header.RCode == dnsmessage.RCodeNameError {
			return false
		}
	default:
		return false
	}
	if header.Truncated || maxDohResponseBytes <= len(response) {
		return true
	}
	return p.SkipAllQuestions() == nil && p.SkipAllAnswers() == nil &&
		p.SkipAllAuthorities() == nil && p.SkipAllAdditionals() == nil
}

// Whether response's first question is query's: the name's labels in any ASCII case,
// and the same type and class. query is a whole message with an uncompressed question,
// and a compressed one in response is not the same, as in DnsResponseForQuery.
func dnsSameFirstQuestion(response []byte, query []byte) bool {
	nameEnd := 12
	for query[nameEnd] != 0 {
		nameEnd += 1 + int(query[nameEnd])
	}
	// the root's zero, and the type and class
	nameEnd += 1
	questionEnd := nameEnd + 4
	if len(response) < questionEnd {
		return false
	}
	// a label's length is below 'A'
	lower := func(b byte) byte {
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		return b
	}
	for i := 12; i < nameEnd; i += 1 {
		if lower(response[i]) != lower(query[i]) {
			return false
		}
	}
	return string(response[nameEnd:questionEnd]) == string(query[nameEnd:questionEnd])
}

// The address of a JSON record that answers qType: of that type, and of its
// address family.
func dohJsonAddr(answer DohAnswer, qType dnsmessage.Type) (netip.Addr, bool) {
	if answer.Type != int(qType) || qType != dnsmessage.TypeA && qType != dnsmessage.TypeAAAA {
		return netip.Addr{}, false
	}
	ip, err := netip.ParseAddr(answer.Data)
	if err != nil || ip.Is4() != (qType == dnsmessage.TypeA) {
		return netip.Addr{}, false
	}
	return ip, true
}

// The value of a JSON record that answers a TXT question.
func dohJsonTxt(answer DohAnswer, qType dnsmessage.Type) (string, bool) {
	if qType != dnsmessage.TypeTXT || answer.Type != int(qType) {
		return "", false
	}
	txt := joinDohJsonTxt(answer.Data)
	return txt, txt != ""
}

// Whether body, of the JSON API, answers the question name and qType. The same
// rule as dohResponseAnswers, but that a body with a record of the asked type
// may leave the question out: servers of this API are not held to send it. A
// body without a Status, such as a sign-in page's object, is no answer, and
// neither is one without a question or such a record that only says a name has
// nothing.
func dohJsonResponseAnswers(body []byte, name string, qType dnsmessage.Type) bool {
	var response struct {
		Status   *int          `json:"Status"`
		Question []DohQuestion `json:"Question"`
		Answer   []DohAnswer   `json:"Answer"`
	}
	if err := json.Unmarshal(body, &response); err != nil || response.Status == nil {
		return false
	}
	// a DNS response code is four bits, 0 through 15; a body with any other
	// status is some other API's error, not an answer
	if *response.Status < 0 || 15 < *response.Status {
		return false
	}
	switch len(response.Question) {
	case 1:
		question := response.Question[0]
		return question.Type == int(qType) &&
			strings.EqualFold(strings.TrimSuffix(question.Name, "."), strings.TrimSuffix(name, "."))
	case 0:
		switch dnsmessage.RCode(*response.Status) {
		case dnsmessage.RCodeSuccess, dnsmessage.RCodeNameError:
			return slices.ContainsFunc(response.Answer, func(answer DohAnswer) bool {
				_, isAddr := dohJsonAddr(answer, qType)
				_, isTxt := dohJsonTxt(answer, qType)
				return isAddr || isTxt
			})
		}
		return true
	default:
		return false
	}
}
