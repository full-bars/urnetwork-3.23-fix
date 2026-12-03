package main

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/net/dns/dnsmessage"
)

func TestExtenderForwardDialControlResolvedDestinations(t *testing.T) {
	dns, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, peer, err := dns.ReadFrom(buf)
			if err != nil {
				return
			}
			var q dnsmessage.Message
			if q.Unpack(buf[:n]) != nil || len(q.Questions) != 1 {
				continue
			}
			question := q.Questions[0]
			response := dnsmessage.Message{Header: dnsmessage.Header{ID: q.ID, Response: true, RecursionAvailable: true}, Questions: q.Questions}
			if question.Type == dnsmessage.TypeA {
				address := [4]byte{127, 0, 0, 1}
				if question.Name.String() == "public.example." {
					address = [4]byte{8, 8, 8, 8}
				}
				response.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: question.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}, Body: &dnsmessage.AResource{A: address}}}
			}
			data, err := response.Pack()
			if err == nil {
				_, _ = dns.WriteTo(data, peer)
			}
		}
	}()
	dialer := defaultExtenderRoleConfig().forwardDialer
	dialer.Resolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp4", dns.LocalAddr().String())
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "udp4", "local.example:53")
	if conn != nil {
		conn.Close()
		t.Fatal("local destination was dialed")
	}
	var refused *connect.ProviderDialRefusedError
	if !errors.As(err, &refused) || refused.Reason != connect.SecurityPolicyReasonNotPublic {
		t.Fatalf("local destination: %v", err)
	}
	conn, err = dialer.DialContext(ctx, "udp4", "public.example:53")
	if err != nil {
		t.Fatalf("public destination: %v", err)
	}
	conn.Close()
}
