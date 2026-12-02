package connect

import (
	"bytes"
	"encoding/base32"
	"encoding/base64"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A short carrier header has no application bytes. It cannot create a
// pump or turn the unused part of the caller's scratch array into payload.
func TestDnsCarrierRequiresCompleteHeaders(t *testing.T) {
	name := dnsmessage.MustNewName("AA.carrier.example.")
	tlds := [][]byte{[]byte("carrier.example.")}
	query := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET}}}
	wire, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, data, _, err, other, _ := decodeDnsRequest(wire, [1024]byte{}, tlds); err == nil || data != nil || other {
		t.Errorf("short request header returned %d bytes, other=%v, err=%v", len(data), other, err)
	}
	answer := dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Answers: []dnsmessage.Resource{{
		Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET},
		Body:   &dnsmessage.TXTResource{TXT: []string{"AA"}},
	}}}
	wire, err = answer.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, data, err := decodeDnsResponse(wire, [1024]byte{}, tlds); err == nil || data != nil {
		t.Errorf("short response header returned %d bytes, err=%v", len(data), err)
	}
}

// Ordinary queries up to the bounded classification limit reach the forwarder,
// while packets above that limit and carrier requests with more than two
// questions are refused.
func TestDnsCarrierBoundsQuestionCount(t *testing.T) {
	tld := []byte("carrier.example.")
	tlds := [][]byte{tld}
	ordinaryQ := dnsmessage.Question{Name: dnsmessage.MustNewName("host.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	header := dnsCarrierTestHeader(1, 1, 0)
	carrierLabel := base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(header[:])
	carrierQ := dnsmessage.Question{Name: dnsmessage.MustNewName(carrierLabel + "." + string(tld)), Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET}

	for _, tc := range []struct {
		name      string
		questions []dnsmessage.Question
		wantErr   bool
		wantOther bool
	}{
		{name: "ordinary 1", questions: []dnsmessage.Question{ordinaryQ}, wantOther: true},
		{name: "ordinary 3", questions: []dnsmessage.Question{ordinaryQ, ordinaryQ, ordinaryQ}, wantOther: true},
		{name: "ordinary 16", questions: make([]dnsmessage.Question, 16), wantOther: true},
		{name: "ordinary 17", questions: make([]dnsmessage.Question, 17), wantErr: true},
		{name: "carrier 2", questions: []dnsmessage.Question{carrierQ, carrierQ}},
		{name: "carrier 3", questions: []dnsmessage.Question{carrierQ, carrierQ, carrierQ}, wantErr: true},
		{name: "mixed 3", questions: []dnsmessage.Question{ordinaryQ, ordinaryQ, carrierQ}, wantErr: true},
	} {
		for i := range tc.questions {
			if tc.questions[i].Name.Length == 0 {
				tc.questions[i] = ordinaryQ
			}
		}
		wire, err := (&dnsmessage.Message{Questions: tc.questions}).Pack()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_, _, data, _, err, other, _ := decodeDnsRequest(wire, [1024]byte{}, tlds)
		if tc.wantErr {
			if err == nil || other || data != nil {
				t.Errorf("%s: got data=%d other=%v err=%v, want error", tc.name, len(data), other, err)
			}
			continue
		}
		if err != nil || other != tc.wantOther {
			t.Errorf("%s: got other=%v err=%v, want other=%v err=nil", tc.name, other, err, tc.wantOther)
		}
	}
}

// Both public constructors must reject a configuration that cannot encode
// even one byte or identify a complete pump header.
func TestDnsCarrierConstructionValidatesWireLimits(t *testing.T) {
	for _, tc := range []string{"no suffix", "long suffix", "long prefix", "zero timeout"} {
		settings := DefaultPacketTranslationSettings()
		settings.DnsTlds = [][]byte{[]byte("carrier.example.")}
		var prefix []byte
		switch tc {
		case "no suffix":
			settings.DnsTlds = nil
		case "long suffix":
			settings.DnsTlds = [][]byte{[]byte(strings.Repeat("a.", 70))}
		case "long prefix":
			prefix = make([]byte, 17)
		case "zero timeout":
			settings.DnsStateTimeout = 0
		}
		conn := newMemoryPacketNetwork().listen(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53})
		pt, err := NewPacketTranslationWithPrefix(t.Context(), PacketTranslationModeDns, conn, settings, prefix)
		if err == nil {
			pt.Close()
			t.Errorf("%s was accepted", tc)
		}
		conn.Close()
	}
}

// A response may spread its bytes over many TXT strings. Check the cumulative
// boundary and the section-count limit independently of how a parser allocates.
func TestDnsResponseCapacityAndAnswerCount(t *testing.T) {
	const headerBytes = 18
	tld := []byte("carrier.example.")
	key := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(make([]byte, headerBytes))
	name := dnsmessage.MustNewName(key + "." + string(tld))
	for _, tc := range []struct {
		size, count int
		valid       bool
	}{{size: 1024, count: 1, valid: true}, {size: 1025, count: 1}, {size: 32, count: 16, valid: true}, {size: 32, count: 17}} {
		msg := dnsmessage.Message{Header: dnsmessage.Header{Response: true}}
		body := bytes.Repeat([]byte{7}, tc.size)
		for i := range tc.count {
			data := body
			if i != 0 {
				data = nil
			}
			var txt []string
			for len(data) > 0 {
				n := min(len(data), 150)
				txt = append(txt, base64.RawStdEncoding.EncodeToString(data[:n]))
				data = data[n:]
			}
			if len(txt) == 0 {
				txt = []string{""}
			}
			msg.Answers = append(msg.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET}, Body: &dnsmessage.TXTResource{TXT: txt}})
		}
		wire, err := msg.Pack()
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, got, err := decodeDnsResponse(wire, [1024]byte{}, [][]byte{tld})
		if tc.valid && (err != nil || !bytes.Equal(got, body[headerBytes:])) || !tc.valid && (err == nil || got != nil) {
			t.Errorf("size %d answers %d returned %d bytes, err %v", tc.size, tc.count, len(got), err)
		}
	}
}

// A refused client response leaves the same socket and translation usable.
func TestDnsClientServesNextResponseAfterRefusal(t *testing.T) {
	network := newMemoryPacketNetwork()
	tld := []byte("carrier.example.")
	conn := network.listen(dnsCarrierTestAddr("192.0.2.1", 41000))
	client, err := NewPacketTranslation(t.Context(), PacketTranslationModeDns, conn, dnsCarrierTestSettings(tld))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := network.listen(dnsCarrierTestAddr("192.0.2.2", 53))
	defer server.Close()

	decoyHeader := dnsCarrierTestHeader(99, 1, 0)
	decoyPayload := append(append([]byte(nil), decoyHeader[:]...), []byte("refused response")...)
	decoyTxt := base64.RawStdEncoding.EncodeToString(decoyPayload)

	validKey := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(decoyHeader[:])
	tooManyAnswers := dnsmessage.Message{Header: dnsmessage.Header{Response: true}}
	for i := range 17 {
		txt := []string{""}
		if i == 0 {
			txt = []string{decoyTxt}
		}
		tooManyAnswers.Answers = append(tooManyAnswers.Answers, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{
				Name:  dnsmessage.MustNewName(validKey + "." + string(tld)),
				Type:  dnsmessage.TypeTXT,
				Class: dnsmessage.ClassINET,
			},
			Body: &dnsmessage.TXTResource{TXT: txt},
		})
	}
	wireTooMany, err := tooManyAnswers.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = server.WriteTo(wireTooMany, conn.addr); err != nil {
		t.Fatal(err)
	}

	crlfPump := dnsmessage.Message{
		Header: dnsmessage.Header{Response: true},
		Answers: []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{
				Name:  dnsmessage.MustNewName(strings.Repeat("A", 28) + "\n." + string(tld)),
				Type:  dnsmessage.TypeTXT,
				Class: dnsmessage.ClassINET,
			},
			Body: &dnsmessage.TXTResource{TXT: []string{decoyTxt}},
		}},
	}
	wireCrlf, err := crlfPump.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = server.WriteTo(wireCrlf, conn.addr); err != nil {
		t.Fatal(err)
	}

	h := dnsCarrierTestHeader(12, 1, 0)
	body := []byte("next client response")
	_, wire, err := encodeDnsResponse(7, h, h, body, [1024]byte{}, tld, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = server.WriteTo(wire, conn.addr); err != nil {
		t.Fatal(err)
	}
	got, _ := readTranslatedPacket(t, "after refused response", client)
	if !bytes.Equal(got, body) || client.ctx.Err() != nil {
		t.Fatalf("received %q, lifecycle %v", got, client.ctx.Err())
	}
}

// An ordinary DNS query with three questions outside the carrier suffix must
// still reach DnsOtherHandler instead of being dropped.
func TestDnsOtherHandlerReceivesThreeQuestionQuery(t *testing.T) {
	network := newMemoryPacketNetwork()
	tld := []byte("carrier.example.")
	serverConn := network.listen(dnsCarrierTestAddr("192.0.2.20", 53))
	defer serverConn.Close()
	peer := network.listen(dnsCarrierTestAddr("192.0.2.21", 40000))
	defer peer.Close()

	type deliveredQuery struct {
		data []byte
		addr net.Addr
	}
	otherCh := make(chan deliveredQuery, 2)
	settings := dnsCarrierTestSettings(tld)
	settings.DnsOtherHandler = func(query []byte, addr net.Addr) {
		otherCh <- deliveredQuery{data: query, addr: addr}
	}
	pt, err := NewPacketTranslation(t.Context(), PacketTranslationModeDecode53, serverConn, settings)
	if err != nil {
		t.Fatal(err)
	}
	defer pt.Close()

	query := dnsmessage.Message{
		Header: dnsmessage.Header{ID: 0x2468},
		Questions: []dnsmessage.Question{
			{Name: dnsmessage.MustNewName("one.other.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
			{Name: dnsmessage.MustNewName("two.other.example."), Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET},
			{Name: dnsmessage.MustNewName("three.other.example."), Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET},
		},
	}
	wire, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.WriteTo(wire, serverConn.addr); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-otherCh:
		if !bytes.Equal(got.data, wire) {
			t.Fatalf("other handler received %x, want %x", got.data, wire)
		}
		if got.addr.String() != peer.addr.String() {
			t.Fatalf("other handler addr = %s, want %s", got.addr, peer.addr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary three-question query did not reach DnsOtherHandler")
	}
}

// A carrier request with three questions is refused without stopping the
// decode worker, so a following valid carrier request is still delivered.
func TestDnsCarrierRefusesThreeQuestionRequestAndContinues(t *testing.T) {
	network := newMemoryPacketNetwork()
	tld := []byte("carrier.example.")
	server := newDnsCarrierTestServer(t, t.Context(), network, tld)
	defer server.translation.Close()
	peer := network.listen(dnsCarrierTestAddr("192.0.2.30", 40000))
	defer peer.Close()

	badHeader := dnsCarrierTestHeader(0x61, 1, 0)
	badPayload := append(append([]byte(nil), badHeader[:]...), []byte("bad3q")...)
	badLabel := base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(badPayload)
	badQ := dnsmessage.Question{
		Name:  dnsmessage.MustNewName(badLabel + "." + string(tld)),
		Type:  dnsmessage.TypeTXT,
		Class: dnsmessage.ClassINET,
	}
	badWire, err := (&dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 0x1111},
		Questions: []dnsmessage.Question{badQ, badQ, badQ},
	}).Pack()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.WriteTo(badWire, server.conn.addr); err != nil {
		t.Fatal(err)
	}

	goodHeader := dnsCarrierTestHeader(0x62, 1, 0)
	goodPayload := []byte("valid after three carrier questions")
	_, goodWire, err := encodeDnsRequest(0x2222, goodHeader, goodPayload, [1024]byte{}, tld)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.WriteTo(goodWire, server.conn.addr); err != nil {
		t.Fatal(err)
	}

	got, _ := readTranslatedPacket(t, "after refused 3-question carrier request", server.translation)
	if !bytes.Equal(got, goodPayload) {
		t.Fatalf("received %q, want %q", got, goodPayload)
	}
	items := server.waitPumpItems(t, 1)
	if items[0].id != 0x2222 || items[0].header != goodHeader {
		t.Fatal("refused three-question carrier request created a response pump")
	}
	if err := server.translation.ctx.Err(); err != nil {
		t.Fatalf("refused three-question carrier request ended the translation: %v", err)
	}
}

// Base32 decoding skips CR and LF characters, so a pump header label of the
// expected encoded length that contains them decodes fewer than 18 bytes and
// must be refused.
func TestDnsResponseRejectsPumpHeaderWithCRLF(t *testing.T) {
	tld := []byte("carrier.example.")
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	wantLen := enc.EncodedLen(18)

	h := dnsCarrierTestHeader(0x71, 1, 0)
	txtPayload := base64.RawStdEncoding.EncodeToString(append(append([]byte(nil), h[:]...), []byte("payload")...))

	for _, tc := range []struct {
		name  string
		label string
	}{
		{name: "trailing LF", label: strings.Repeat("A", 28) + "\n"},
		{name: "leading CR", label: "\r" + strings.Repeat("A", 28)},
		{name: "mixed CRLF", label: strings.Repeat("A", 26) + "\r\n\n"},
	} {
		if len(tc.label) != wantLen {
			t.Fatalf("%s: label length = %d, want %d", tc.name, len(tc.label), wantLen)
		}
		msg := dnsmessage.Message{
			Header: dnsmessage.Header{Response: true},
			Answers: []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{
					Name:  dnsmessage.MustNewName(tc.label + "." + string(tld)),
					Type:  dnsmessage.TypeTXT,
					Class: dnsmessage.ClassINET,
				},
				Body: &dnsmessage.TXTResource{TXT: []string{txtPayload}},
			}},
		}
		wire, err := msg.Pack()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_, _, _, data, err := decodeDnsResponse(wire, [1024]byte{}, [][]byte{tld})
		if err == nil || data != nil {
			t.Errorf("%s: got %d bytes, err=%v, want error", tc.name, len(data), err)
		}
	}
}
