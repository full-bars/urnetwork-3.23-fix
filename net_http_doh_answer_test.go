package connect

// What counts as a DoH server's answer (net_http_doh_answer.go), on synthetic
// servers and a synthetic clock.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	testDohAnswerFirstUrl  = "https://192.0.2.71/dns-query"
	testDohAnswerSecondUrl = "https://192.0.2.72/dns-query"
)

var testDohAnswerAddr = netip.MustParseAddr("198.51.100.25")

type testDohRoundTripper func(*http.Request) (*http.Response, error)

func (self testDohRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return self(request)
}

// A body a server sends with HTTP 200, made of its right answer to query.
type testDohBody struct {
	name string
	make func(t *testing.T, query []byte, right []byte) []byte
}

func testDohRequestWire(t *testing.T, request *http.Request) []byte {
	t.Helper()
	query, err := base64.RawURLEncoding.DecodeString(request.URL.Query().Get("dns"))
	if err != nil {
		t.Fatal(err)
	}
	return query
}

// The response to query with rcode and, for an A or AAAA question, an address
// of each of addrs that has the asked family.
func testDohReply(t *testing.T, query []byte, rcode dnsmessage.RCode, addrs ...netip.Addr) []byte {
	t.Helper()
	var message dnsmessage.Message
	if err := message.Unpack(query); err != nil {
		t.Fatal(err)
	}
	message.Response = true
	message.RCode = rcode
	question := message.Questions[0]
	header := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 60}
	for _, addr := range addrs {
		switch {
		case question.Type == dnsmessage.TypeA && addr.Is4():
			message.Answers = append(message.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AResource{A: addr.As4()}})
		case question.Type == dnsmessage.TypeAAAA && addr.Is6():
			message.Answers = append(message.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AAAAResource{AAAA: addr.As16()}})
		}
	}
	wire, err := message.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func testDohBodyResponse(request *http.Request, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/dns-message"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       request,
	}
}

// response less its one question, which no record of it may point into.
func testDohWithoutQuestion(response []byte) []byte {
	questionEnd := 12
	for response[questionEnd] != 0 {
		questionEnd += 1 + int(response[questionEnd])
	}
	questionEnd += 5
	body := append(bytes.Clone(response[:12]), response[questionEnd:]...)
	binary.BigEndian.PutUint16(body[4:6], 0)
	return body
}

// response marked as truncated.
func testDohTruncated(response []byte) []byte {
	body := bytes.Clone(response)
	body[2] |= 0x02
	return body
}

func testDohAnswerSettings(format DohFormat, dohUrls ...string) *DohSettings {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.IpVersion = 4
	settings.DohServerStagger = 0
	servers := []DohServer{}
	for _, dohUrl := range dohUrls {
		servers = append(servers, DohServer{Url: dohUrl, Format: format})
	}
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:      true,
		RemoteDohServersIpv4: servers,
	}
	return settings
}

// Bodies that are no answer to the query.
func testDohNoAnswers() []testDohBody {
	// a whole answer, with an address, to query's question with one part changed
	other := func(change func(question *dnsmessage.Question)) func(*testing.T, []byte, []byte) []byte {
		return func(t *testing.T, query []byte, right []byte) []byte {
			var message dnsmessage.Message
			if err := message.Unpack(query); err != nil {
				t.Fatal(err)
			}
			change(&message.Questions[0])
			otherQuery, err := message.Pack()
			if err != nil {
				t.Fatal(err)
			}
			return testDohReply(t, otherQuery, dnsmessage.RCodeSuccess, netip.MustParseAddr("203.0.113.66"))
		}
	}
	text := func(body string) func(*testing.T, []byte, []byte) []byte {
		return func(*testing.T, []byte, []byte) []byte {
			return []byte(body)
		}
	}
	return []testDohBody{
		{"text", text("not a dns message at all")},
		{"a page", text("<!DOCTYPE html><html><body>Sign in</body></html>")},
		{"nothing", text("")},
		{"a header", func(_ *testing.T, _ []byte, right []byte) []byte { return right[:12] }},
		{"the query", func(_ *testing.T, query []byte, _ []byte) []byte { return query }},
		{"a cut answer", func(_ *testing.T, _ []byte, right []byte) []byte { return right[:len(right)-1] }},
		{"another name", other(func(question *dnsmessage.Question) {
			question.Name = dnsmessage.MustNewName("other.example.")
		})},
		{"a name of the same length", other(func(question *dnsmessage.Question) {
			question.Name.Data[0] ^= 1
		})},
		{"another type", other(func(question *dnsmessage.Question) {
			question.Type = dnsmessage.TypeMX
		})},
		{"another class", other(func(question *dnsmessage.Question) {
			question.Class = dnsmessage.ClassCHAOS
		})},
		{"another operation", func(_ *testing.T, _ []byte, right []byte) []byte {
			body := bytes.Clone(right)
			body[2] |= byte(4 << 3)
			return body
		}},
		{"two questions", func(t *testing.T, _ []byte, right []byte) []byte {
			var message dnsmessage.Message
			if err := message.Unpack(right); err != nil {
				t.Fatal(err)
			}
			message.Questions = append(message.Questions, message.Questions[0])
			body, err := message.Pack()
			if err != nil {
				t.Fatal(err)
			}
			return body
		}},
		{"no question", func(_ *testing.T, _ []byte, right []byte) []byte {
			return testDohWithoutQuestion(right)
		}},
	}
}

// Two servers asked together: the first sends what body makes, and the second
// its right answer once release is closed.
func testDohAnswerCache(t *testing.T, body testDohBody, release <-chan struct{}) *DohCache {
	cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl, testDohAnswerSecondUrl))
	cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
		query := testDohRequestWire(t, request)
		response := testDohReply(t, query, dnsmessage.RCodeSuccess, testDohAnswerAddr)
		if strings.Contains(testDohAnswerFirstUrl, request.URL.Host) {
			response = body.make(t, query, response)
		} else {
			select {
			case <-release:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
		}
		return testDohBodyResponse(request, response), nil
	})
	return cache
}

// A name's addresses are those of the server that has them, also when another
// server was first with a body that is no answer.
func TestDohLookupWaitsForAnAnswerToTheQuestion(t *testing.T) {
	for _, body := range testDohNoAnswers() {
		t.Run(body.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				cache := testDohAnswerCache(t, body, release)
				defer cache.Close()
				done := make(chan []netip.Addr, 1)
				go func() {
					addrs, _ := cache.QueryResult(context.Background(), "A", "page.example")
					done <- addrs
				}()
				synctest.Wait()
				close(release)
				if addrs := <-done; len(addrs) != 1 || addrs[0] != testDohAnswerAddr {
					t.Errorf("the name has %v, want %v", addrs, testDohAnswerAddr)
				}
			})
		})
	}
}

// The raw forwarder (the extender's dns port) waits for an answer too.
func TestDohForwardWaitsForAnAnswerToTheQuestion(t *testing.T) {
	for _, body := range testDohNoAnswers() {
		t.Run(body.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				cache := testDohAnswerCache(t, body, release)
				defer cache.Close()
				done := make(chan []byte, 1)
				go func() {
					response, _ := cache.Forward(context.Background(), dnsmessage.TypeA, "page.example")
					done <- response
				}()
				synctest.Wait()
				close(release)
				var message dnsmessage.Message
				if err := message.Unpack(<-done); err != nil {
					t.Fatalf("forwarded no message: %v", err)
				}
				if len(message.Questions) != 1 || message.Questions[0].Name.String() != "page.example." || len(message.Answers) != 1 {
					t.Errorf("forwarded %v", message)
				}
			})
		})
	}
}

// Bodies that are an answer, though not the plainest one, are taken.
func TestDohTakesTheAnswersServersSend(t *testing.T) {
	for _, body := range []testDohBody{
		{"the name in other case", func(_ *testing.T, _ []byte, right []byte) []byte {
			out := bytes.Clone(right)
			out[13] ^= 0x20
			return out
		}},
		{"truncated with a record", func(_ *testing.T, _ []byte, right []byte) []byte {
			return testDohTruncated(right)
		}},
		{"bytes past the end", func(_ *testing.T, _ []byte, right []byte) []byte {
			return append(bytes.Clone(right), 1, 2, 3)
		}},
	} {
		t.Run(body.name, func(t *testing.T) {
			cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl))
			defer cache.Close()
			cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
				query := testDohRequestWire(t, request)
				return testDohBodyResponse(request, body.make(t, query, testDohReply(t, query, dnsmessage.RCodeSuccess, testDohAnswerAddr))), nil
			})
			if addrs, _ := cache.QueryResult(t.Context(), "A", "page.example"); len(addrs) != 1 || addrs[0] != testDohAnswerAddr {
				t.Errorf("the name has %v, want %v", addrs, testDohAnswerAddr)
			}
		})
	}
}

// Answers that are truncated before the first record of the asked type.
func testDohTruncatedAnswers() []testDohBody {
	return []testDohBody{
		{"no record", func(t *testing.T, query []byte, _ []byte) []byte {
			return testDohTruncated(testDohReply(t, query, dnsmessage.RCodeSuccess))
		}},
		{"a record that is not there", func(t *testing.T, query []byte, _ []byte) []byte {
			body := testDohTruncated(testDohReply(t, query, dnsmessage.RCodeSuccess))
			binary.BigEndian.PutUint16(body[6:8], 1)
			return body
		}},
		{"a record cut short", func(_ *testing.T, _ []byte, right []byte) []byte {
			return testDohTruncated(right[:len(right)-2])
		}},
	}
}

// A truncated answer without a record does not say that the name has none: the
// server has failed the question, and nothing is kept.
func TestDohLookupTakesNoTruncatedAnswerForNone(t *testing.T) {
	for _, body := range testDohTruncatedAnswers() {
		t.Run(body.name, func(t *testing.T) {
			truncates := true
			cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl))
			defer cache.Close()
			cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
				query := testDohRequestWire(t, request)
				response := testDohReply(t, query, dnsmessage.RCodeSuccess, testDohAnswerAddr)
				if truncates {
					response = body.make(t, query, response)
				}
				return testDohBodyResponse(request, response), nil
			})
			if addrs, authoritative := cache.QueryResult(t.Context(), "A", "page.example"); authoritative || len(addrs) != 0 {
				t.Errorf("the name has %v, authoritative %t", addrs, authoritative)
			}
			truncates = false
			if addrs, _ := cache.QueryResult(t.Context(), "A", "page.example"); len(addrs) != 1 {
				t.Errorf("afterwards the name has %v", addrs)
			}
		})
	}
}

// That there is no such name needs no record, so a truncated answer says it too.
func TestDohTakesAnAnswerWithoutRecords(t *testing.T) {
	for _, c := range []struct {
		label     string
		rcode     dnsmessage.RCode
		truncated bool
	}{
		{"no data", dnsmessage.RCodeSuccess, false},
		{"no name", dnsmessage.RCodeNameError, false},
		{"no name, truncated", dnsmessage.RCodeNameError, true},
	} {
		t.Run(c.label, func(t *testing.T) {
			cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl))
			defer cache.Close()
			cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
				body := testDohReply(t, testDohRequestWire(t, request), c.rcode)
				if c.truncated {
					body = testDohTruncated(body)
				}
				return testDohBodyResponse(request, body), nil
			})
			if addrs, authoritative := cache.QueryResult(t.Context(), "A", "page.example"); !authoritative || len(addrs) != 0 {
				t.Errorf("the name has %v, authoritative %t", addrs, authoritative)
			}
		})
	}
}

// An error is a server's answer with or without the question: the server is
// reached, which a lookup's caller tells from a path on which nothing answers.
func TestDohTakesAnErrorWithoutItsQuestion(t *testing.T) {
	for _, rcode := range []dnsmessage.RCode{
		dnsmessage.RCodeFormatError, dnsmessage.RCodeServerFailure, dnsmessage.RCodeNotImplemented, dnsmessage.RCodeRefused,
	} {
		cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl))
		cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
			return testDohBodyResponse(request, testDohWithoutQuestion(testDohReply(t, testDohRequestWire(t, request), rcode))), nil
		})
		if _, _, responded := dohQueryWireRaw(t.Context(), cache.httpClient, testDohAnswerFirstUrl, dnsmessage.TypeA, "page.example"); !responded {
			t.Errorf("%v: the server did not respond", rcode)
		}
		cache.Close()
	}
}

// The JSON API has the same rule: a body that is not an answer to the question
// is that server's failure, not "no such address".
func TestDohJsonLookupWaitsForAnAnswerToTheQuestion(t *testing.T) {
	right := fmt.Sprintf(`{"Status":0,"Question":[{"name":"page.example.","type":1}],"Answer":[{"type":1,"TTL":60,"data":%q}]}`, testDohAnswerAddr)
	for name, body := range map[string]string{
		"an empty object":        `{}`,
		"a sign-in object":       `{"error":"login required"}`,
		"no question, no record": `{"Status":0}`,
		"no such name, unasked":  `{"Status":3}`,
		"another name":           `{"Status":0,"Question":[{"name":"other.example.","type":1}]}`,
		"another type":           `{"Status":0,"Question":[{"name":"page.example.","type":28}]}`,
		"truncated":              `{"Status":0,"TC":true,"Question":[{"name":"page.example.","type":1}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				cache := NewDohCache(testDohAnswerSettings(DohFormatJson, testDohAnswerFirstUrl, testDohAnswerSecondUrl))
				defer cache.Close()
				cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
					if strings.Contains(testDohAnswerFirstUrl, request.URL.Host) {
						return testDohBodyResponse(request, []byte(body)), nil
					}
					select {
					case <-release:
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
					return testDohBodyResponse(request, []byte(right)), nil
				})
				done := make(chan []netip.Addr, 1)
				go func() {
					addrs, _ := cache.QueryResult(context.Background(), "A", "page.example")
					done <- addrs
				}()
				synctest.Wait()
				close(release)
				if addrs := <-done; len(addrs) != 1 || addrs[0] != testDohAnswerAddr {
					t.Errorf("the name has %v, want %v", addrs, testDohAnswerAddr)
				}
			})
		})
	}
}

// JSON bodies that hold no record of an A question.
func testDohJsonWrongRecords() map[string]string {
	question := `"Question":[{"name":"page.example.","type":1}]`
	return map[string]string{
		"an AAAA record, truncated":         `{"Status":0,"TC":true,` + question + `,"Answer":[{"type":28,"TTL":60,"data":"2001:db8::1"}]}`,
		"an IPv6 address as an A record":    `{"Status":0,"TC":true,` + question + `,"Answer":[{"type":1,"TTL":60,"data":"2001:db8::1"}]}`,
		"a TXT record with an address":      `{"Status":0,"TC":true,` + question + `,"Answer":[{"type":16,"TTL":60,"data":"203.0.113.9"}]}`,
		"a TXT record":                      `{"Status":0,"TC":true,` + question + `,"Answer":[{"type":16,"TTL":60,"data":"\"hello\""}]}`,
		"an AAAA record":                    `{"Status":0,` + question + `,"Answer":[{"type":28,"TTL":60,"data":"2001:db8::1"}]}`,
		"no question, a null record":        `{"Status":0,"Answer":[null]}`,
		"no question, an empty record":      `{"Status":0,"Answer":[{}]}`,
		"no question, another type":         `{"Status":0,"Answer":[{"type":28,"TTL":60,"data":"2001:db8::1"}]}`,
		"no question, truncated, no record": `{"Status":0,"TC":true,"Answer":[null]}`,
		"no question, no such name":         `{"Status":3,"Answer":[null]}`,
	}
}

// A record of another type or family is no address of the asked one, whichever
// of the two servers answers first.
func TestDohJsonTakesOnlyTheAskedRecords(t *testing.T) {
	right := fmt.Sprintf(`{"Status":0,"Question":[{"name":"page.example.","type":1}],"Answer":[{"type":1,"TTL":60,"data":%q}]}`, testDohAnswerAddr)
	for name, body := range testDohJsonWrongRecords() {
		for _, wrongFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/wrong first %t", name, wrongFirst), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					release := make(chan struct{})
					cache := NewDohCache(testDohAnswerSettings(DohFormatJson, testDohAnswerFirstUrl, testDohAnswerSecondUrl))
					defer cache.Close()
					cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
						isWrong := strings.Contains(testDohAnswerFirstUrl, request.URL.Host)
						if isWrong != wrongFirst {
							select {
							case <-release:
							case <-request.Context().Done():
								return nil, request.Context().Err()
							}
						}
						if isWrong {
							return testDohBodyResponse(request, []byte(body)), nil
						}
						return testDohBodyResponse(request, []byte(right)), nil
					})
					done := make(chan []netip.Addr, 1)
					go func() {
						addrs, _ := cache.QueryResult(context.Background(), "A", "page.example")
						done <- addrs
					}()
					synctest.Wait()
					close(release)
					if addrs := <-done; len(addrs) != 1 || addrs[0] != testDohAnswerAddr {
						t.Errorf("the name has %v, want %v", addrs, testDohAnswerAddr)
					}
				})
			})
		}
	}
}

// The raw forwarder takes no truncated answer without a record of the asked
// type: it waits for the server that has one.
func TestDohForwardTakesNoTruncatedAnswerForNone(t *testing.T) {
	for _, body := range testDohTruncatedAnswers() {
		t.Run(body.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				cache := testDohAnswerCache(t, body, release)
				defer cache.Close()
				done := make(chan []byte, 1)
				go func() {
					response, _ := cache.Forward(context.Background(), dnsmessage.TypeA, "page.example")
					done <- response
				}()
				synctest.Wait()
				close(release)
				var message dnsmessage.Message
				if err := message.Unpack(<-done); err != nil {
					t.Fatalf("forwarded no message: %v", err)
				}
				if len(message.Questions) != 1 || message.Questions[0].Name.String() != "page.example." || len(message.Answers) != 1 {
					t.Errorf("forwarded %v", message)
				}
			})
		})
	}
}

// One server's truncated NOERROR is usable only when it holds a complete
// record of the asked type; a whole NOERROR with no record is usable still.
func TestDohQueryWireRawTruncatedAnswerNeedsARecord(t *testing.T) {
	cases := []struct {
		name   string
		make   func(t *testing.T, query []byte, right []byte) []byte
		usable bool
	}{
		{"no record", func(t *testing.T, query []byte, _ []byte) []byte {
			return testDohTruncated(testDohReply(t, query, dnsmessage.RCodeSuccess))
		}, false},
		{"a record that is not there", func(t *testing.T, query []byte, _ []byte) []byte {
			body := testDohTruncated(testDohReply(t, query, dnsmessage.RCodeSuccess))
			binary.BigEndian.PutUint16(body[6:8], 1)
			return body
		}, false},
		{"a record cut short", func(_ *testing.T, _ []byte, right []byte) []byte {
			return testDohTruncated(right[:len(right)-2])
		}, false},
		{"truncated with a record", func(_ *testing.T, _ []byte, right []byte) []byte {
			return testDohTruncated(right)
		}, true},
		{"no data", func(t *testing.T, query []byte, _ []byte) []byte {
			return testDohReply(t, query, dnsmessage.RCodeSuccess)
		}, true},
		{"no name", func(t *testing.T, query []byte, _ []byte) []byte {
			return testDohReply(t, query, dnsmessage.RCodeNameError)
		}, true},
		{"no name, truncated", func(t *testing.T, query []byte, _ []byte) []byte {
			return testDohTruncated(testDohReply(t, query, dnsmessage.RCodeNameError))
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl))
			defer cache.Close()
			cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
				query := testDohRequestWire(t, request)
				right := testDohReply(t, query, dnsmessage.RCodeSuccess, testDohAnswerAddr)
				return testDohBodyResponse(request, c.make(t, query, right)), nil
			})
			answer, usable, responded := dohQueryWireRaw(t.Context(), cache.httpClient, testDohAnswerFirstUrl, dnsmessage.TypeA, "page.example")
			if !responded {
				t.Error("the server did not respond")
			}
			if usable != c.usable || (answer != nil) != c.usable {
				t.Errorf("usable = %t, answer %d bytes, want usable %t", usable, len(answer), c.usable)
			}
		})
	}
}

// A JSON body whose status is not a DNS response code is no answer, whichever
// its question or answer records.
func TestDohJsonStatusOutsideDnsRcodesIsNoResponse(t *testing.T) {
	for _, c := range []struct {
		name   string
		body   string
		answer bool
	}{
		{"403 error object", `{"status":403,"message":"blocked"}`, false},
		{"502", `{"status":502}`, false},
		{"negative", `{"Status":-1}`, false},
		{"16", `{"Status":16}`, false},
		{"65536 with a record", `{"Status":65536,"Answer":[{"type":1,"TTL":60,"data":"198.51.100.25"}]}`, false},
		{"403 with the question", `{"status":403,"Question":[{"name":"page.example.","type":1}]}`, false},
		{"refused", `{"Status":5}`, true},
		{"formerr", `{"Status":1}`, true},
	} {
		if got := dohJsonResponseAnswers([]byte(c.body), "page.example", dnsmessage.TypeA); got != c.answer {
			t.Errorf("%s: answer = %t, want %t", c.name, got, c.answer)
		}
	}
}

// A JSON error object with a status outside 0..15 is the primary server's
// failure, so the backup server is asked for the address.
func TestDohJsonInvalidStatusFallsBackToBackup(t *testing.T) {
	primaryUrl := "https://192.0.2.81/dns-query"
	backupUrl := "https://192.0.2.82/dns-query"
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.IpVersion = 4
	settings.DohServerStagger = 0
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:      true,
		RemoteDohServersIpv4: []DohServer{{Url: primaryUrl, Format: DohFormatJson}},
		BackupDohServersIpv4: []DohServer{{Url: backupUrl, Format: DohFormatJson}},
	}
	cache := NewDohCache(settings)
	defer cache.Close()
	backupAsked := 0
	cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Host {
		case "192.0.2.81":
			return testDohBodyResponse(request, []byte(`{"status":403,"message":"blocked"}`)), nil
		case "192.0.2.82":
			backupAsked++
			body := fmt.Sprintf(`{"Status":0,"Question":[{"name":"page.example.","type":1}],"Answer":[{"type":1,"TTL":60,"data":%q}]}`, testDohAnswerAddr)
			return testDohBodyResponse(request, []byte(body)), nil
		}
		t.Errorf("asked unknown host %s", request.URL.Host)
		return testDohBodyResponse(request, []byte(`{}`)), nil
	})
	addrs, _ := cache.QueryResult(t.Context(), "A", "page.example")
	if len(addrs) != 1 || addrs[0] != testDohAnswerAddr {
		t.Errorf("the name has %v, want %v", addrs, testDohAnswerAddr)
	}
	if backupAsked != 1 {
		t.Errorf("backup asked %d times, want 1", backupAsked)
	}
}

// Alone, such a body does not say that the name has no address unless it is a
// whole answer to the question.
func TestDohJsonWrongRecordsAloneAreNoAddress(t *testing.T) {
	for name, body := range testDohJsonWrongRecords() {
		t.Run(name, func(t *testing.T) {
			cache := NewDohCache(testDohAnswerSettings(DohFormatJson, testDohAnswerFirstUrl))
			defer cache.Close()
			cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
				return testDohBodyResponse(request, []byte(body)), nil
			})
			addrs, authoritative := cache.QueryResult(t.Context(), "A", "page.example")
			// the one whole answer to the question: no A record
			if want := name == "an AAAA record"; len(addrs) != 0 || authoritative != want {
				t.Errorf("the name has %v, authoritative %t, want none and %t", addrs, authoritative, want)
			}
		})
	}
}
