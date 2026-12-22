package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// serveSocks5ConnectAction runs a local net.Pipe SOCKS5 server that performs
// the requested action at greeting or CONNECT reply. No network, no sleeps.
// For eof-connect-reply it waits for the client to set its reply read deadline
// before closing, so the hangup arrives as EOF on the read rather than as an
// ErrClosedPipe from net.Pipe's deadline setter.
func serveSocks5ConnectAction(conn net.Conn, action string, replyCode byte, readDeadlineSet <-chan struct{}) {
	defer conn.Close()
	var greeting [3]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil {
		return
	}
	if action == "eof-greeting" {
		return
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return
	}
	var request [22]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		return
	}
	if action == "eof-connect-reply" {
		if readDeadlineSet != nil {
			select {
			case <-readDeadlineSet:
			case <-time.After(5 * time.Second):
			}
		}
		return
	}
	_, _ = conn.Write([]byte{5, replyCode, 0, 1, 0, 0, 0, 0, 0, 0})
}

// readDeadlineSignalConn closes signal once the client sets a read deadline,
// letting the pipe server order a peer hangup after the deadline call the way
// a real socket does.
type readDeadlineSignalConn struct {
	net.Conn
	once   sync.Once
	signal chan struct{}
}

func (c *readDeadlineSignalConn) SetReadDeadline(t time.Time) error {
	err := c.Conn.SetReadDeadline(t)
	c.once.Do(func() { close(c.signal) })
	return err
}

func dialSocks5ConnectAction(ctx context.Context, settings *connect.ProxySettings, target, action string, replyCode byte) (byte, error) {
	client, server := net.Pipe()
	defer client.Close()
	deadline := time.Now().Add(5 * time.Second)
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	readDeadlineSet := make(chan struct{})
	go serveSocks5ConnectAction(server, action, replyCode, readDeadlineSet)
	wrapped := &readDeadlineSignalConn{Conn: client, signal: readDeadlineSet}
	return proxyIPv6ConnectOnConn(ctx, wrapped, settings, net.ParseIP(target))
}

func enableOption1IPv6Probe(t *testing.T) {
	t.Helper()
	oldState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = oldState })
	if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
}

func TestOption1Stage1RulesetRefusalNoControl(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	if got := proxyIPv6Reply(0x02); got != proxyIPv6No {
		t.Fatalf("proxyIPv6Reply(0x02) = %s, want no", got)
	}

	var connectCalls, controlCalls atomic.Int32
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			connectCalls.Add(1)
			return 0x02, nil
		},
		control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			controlCalls.Add(1)
			return 0x00, nil
		},
	}
	res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
	if !ok {
		t.Fatal("stage reported no measurement")
	}
	if res.Status != proxyIPv6No {
		t.Fatalf("status = %s, want no", res.Status)
	}
	if connectCalls.Load() != 4 {
		t.Fatalf("connect calls = %d, want 4 (two targets plus two confirmation destinations)", connectCalls.Load())
	}
	if controlCalls.Load() != 0 {
		t.Fatalf("control calls = %d, want 0", controlCalls.Load())
	}
}

func TestOption1Stage1GeneralFailureAndHangupNeedsSecondPass(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name   string
		action string
		code   byte
	}{
		{"general failure 0x01", "reply", 0x01},
		{"connect reply EOF hangup", "eof-connect-reply", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			waits := stubIPv6ConfirmWait(t)
			var connectCalls, controlCalls atomic.Int32
			dials := proxyIPv6Dials{
				connect: func(ctx context.Context, s *connect.ProxySettings, target string) (byte, error) {
					connectCalls.Add(1)
					return dialSocks5ConnectAction(ctx, s, target, tc.action, tc.code)
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != proxyIPv6No {
				t.Fatalf("status = %s, want no", res.Status)
			}
			if connectCalls.Load() != 4 {
				t.Fatalf("IPv6 connect calls = %d, want 4 (two passes over two targets)", connectCalls.Load())
			}
			if controlCalls.Load() != 1 {
				t.Fatalf("IPv4 control calls = %d, want 1", controlCalls.Load())
			}
			if waits.Load() != 1 {
				t.Fatalf("confirmation waits = %d, want 1", waits.Load())
			}
		})
	}
}

func TestOption1Stage1TimeoutNeedsSecondPass(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	waits := stubIPv6ConfirmWait(t)
	var connectCalls, controlCalls atomic.Int32
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			connectCalls.Add(1)
			return 0, proxyIPv6ConnectTimeout{errors.New("timeout")}
		},
		control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			controlCalls.Add(1)
			return 0x00, nil
		},
	}
	res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
	if !ok {
		t.Fatal("stage reported no measurement")
	}
	if res.Status != proxyIPv6No {
		t.Fatalf("status = %s, want no", res.Status)
	}
	if connectCalls.Load() != 4 {
		t.Fatalf("IPv6 connect calls = %d, want 4 (two passes over two targets)", connectCalls.Load())
	}
	if controlCalls.Load() != 1 {
		t.Fatalf("IPv4 control calls = %d, want 1", controlCalls.Load())
	}
	if waits.Load() != 1 {
		t.Fatalf("confirmation waits = %d, want 1", waits.Load())
	}
}

func TestOption1Stage1GreetingFailureAndFailedControlStayUnknown(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	t.Run("EOF during greeting stays unknown", func(t *testing.T) {
		var controlCalls atomic.Int32
		dials := proxyIPv6Dials{
			connect: func(ctx context.Context, s *connect.ProxySettings, target string) (byte, error) {
				return dialSocks5ConnectAction(ctx, s, target, "eof-greeting", 0)
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				controlCalls.Add(1)
				return 0x00, nil
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok {
			t.Fatal("stage reported no measurement")
		}
		if res.Status != proxyIPv6Unknown {
			t.Fatalf("status = %s, want unknown", res.Status)
		}
		if controlCalls.Load() != 0 {
			t.Fatalf("control calls = %d, want 0 (greeting failure cannot become no)", controlCalls.Load())
		}
	})

	t.Run("0x01 with failed IPv4 control stays unknown", func(t *testing.T) {
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				return 0x01, nil
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				return 0, errors.New("proxy unreachable")
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6Unknown {
			t.Fatalf("got %+v, %v; want unknown", res, ok)
		}
	})

	t.Run("CONNECT reply EOF with failed IPv4 control stays unknown", func(t *testing.T) {
		dials := proxyIPv6Dials{
			connect: func(ctx context.Context, s *connect.ProxySettings, target string) (byte, error) {
				return dialSocks5ConnectAction(ctx, s, target, "eof-connect-reply", 0)
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				return 0, errors.New("proxy unreachable")
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6Unknown {
			t.Fatalf("got %+v, %v; want unknown", res, ok)
		}
	})
}

func TestOption1Stage1MixedTargetSucceeds(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	for _, firstAction := range []string{"0x01", "eof-connect-reply"} {
		t.Run(firstAction, func(t *testing.T) {
			var calls atomic.Int32
			dials := proxyIPv6Dials{
				connect: func(ctx context.Context, s *connect.ProxySettings, target string) (byte, error) {
					n := calls.Add(1)
					if n == 1 {
						if firstAction == "0x01" {
							return dialSocks5ConnectAction(ctx, s, target, "reply", 0x01)
						}
						return dialSocks5ConnectAction(ctx, s, target, "eof-connect-reply", 0)
					}
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok || res.Status != proxyIPv6Yes || res.UDP != "yes" {
				t.Fatalf("got %+v, %v; want yes/yes", res, ok)
			}
		})
	}
}

func TestOption1Stage2CachedTCPExitReuseAndExpiry(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	// Pin the stage clock so the recorded exit time is exactly the passed
	// sweep time and the 6 hour boundary is deterministic.
	oldStageNow := proxyIPv6StageNow
	clock := time.Now()
	proxyIPv6StageNow = func() time.Time { return clock }
	t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })

	var tcpCalls atomic.Int32
	tcpAnswer := "2001:db8::1"
	udpAnswer := "2001:db8::1"
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			return 0x00, nil
		},
		tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			tcpCalls.Add(1)
			return tcpAnswer, nil
		},
		udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			return udpAnswer, nil
		},
	}

	// First run queries TCP exit.
	r1, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, t0, dials)
	if !ok || r1.TCPExit != "2001:db8::1" || tcpCalls.Load() != 1 {
		t.Fatalf("run 1: %+v, calls=%d", r1, tcpCalls.Load())
	}

	// Within 6h (at +2h): reuses cached TCP exit without calling tcpExit.
	r2, ok := runProxyIPv6Stage(context.Background(), settings, r1, t0.Add(2*time.Hour), dials)
	if !ok || r2.TCPExit != "2001:db8::1" || r2.UDP != "yes" || tcpCalls.Load() != 1 {
		t.Fatalf("run 2 (+2h): %+v, calls=%d, want reuse (calls=1)", r2, tcpCalls.Load())
	}

	// At +5h: still within 6h of t0, still reuses without extending the window.
	r3, ok := runProxyIPv6Stage(context.Background(), settings, r2, t0.Add(5*time.Hour), dials)
	if !ok || tcpCalls.Load() != 1 {
		t.Fatalf("run 3 (+5h): calls=%d, want 1", tcpCalls.Load())
	}

	// At +6h: window from t0 expired even though r3 ran at +5h; must re-query.
	r4, ok := runProxyIPv6Stage(context.Background(), settings, r3, t0.Add(proxyTCPExitMaxAge), dials)
	if !ok || tcpCalls.Load() != 2 {
		t.Fatalf("run 4 (+6h): calls=%d, want 2 (expired)", tcpCalls.Load())
	}

	// If proxy rotates IPv6 exit within 6h of r4, mismatch triggers fresh TCP exit check.
	tcpAnswer = "2001:db8::9"
	udpAnswer = "2001:db8::9"
	r5, ok := runProxyIPv6Stage(context.Background(), settings, r4, t0.Add(proxyTCPExitMaxAge+time.Hour), dials)
	if !ok || tcpCalls.Load() != 3 || r5.TCPExit != "2001:db8::9" || r5.UDP != "yes" {
		t.Fatalf("run 5 (rotated exit): %+v, calls=%d, want 3 and yes", r5, tcpCalls.Load())
	}
}

// The shortcut runs on the real IPv4 open path: a loopback SOCKS5 server that
// refuses UDP ASSOCIATE with 0x07 makes checkProxyUDP set the typed refusal
// flag, skips Stage 3, and records udp no.
func TestOption1Stage3FreshIPv4NoRelayRefusedProducesUDPNo(t *testing.T) {
	oldState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = oldState })
	if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	server := startFakeSocks5(t, "", "", true)
	settings := proxySettingsFor(server)

	var udpStageCalls atomic.Int32
	store := newProxyUDPCheckStore(checkProxyUDP)
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				return 0x00, nil
			},
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				return "2001:db8::1", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				udpStageCalls.Add(1)
				return "", errors.New("should not be called when the relay itself refused")
			},
		}
		return runProxyIPv6Stage(ctx, s, prev, at, dials)
	}

	res := store.Check(withIPv6Sweep(context.Background()), settings, now)
	if res.Status != proxyUDPNoRelay {
		t.Fatalf("IPv4 UDP status = %v, want no_relay", res.Status)
	}
	store.mu.Lock()
	relayUnavailable := store.entries[settings.Key()].result.relayUnavailable
	store.mu.Unlock()
	if !relayUnavailable {
		t.Fatal("typed UDP ASSOCIATE refusal did not set relayUnavailable on the IPv4 result")
	}
	if udpStageCalls.Load() != 0 {
		t.Fatalf("Stage 3 udpExit called %d times, want 0", udpStageCalls.Load())
	}
	cov := store.ipv6Coverage([]string{settings.Key()}, now)
	if cov.Yes != 1 || cov.UDPNo != 1 || cov.UDPUnknown != 0 {
		t.Fatalf("ipv6Coverage = %+v, want Yes=1 UDPNo=1 UDPUnknown=0", cov)
	}
}

// A proxy that opens the UDP relay and carries IPv6 UDP but answers no IPv4
// STUN must still run the IPv6 STUN probe and decide on its own evidence.
func TestOption1Stage3FreshIPv4STUNSilentStillProbesIPv6(t *testing.T) {
	enableOption1IPv6Probe(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.6:1080"}
	for _, tc := range []struct {
		name    string
		udpExit func(context.Context, *connect.ProxySettings) (string, error)
		wantUDP string
	}{
		{
			name: "ipv6 stun works through the relay",
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				return "2001:db8::1", nil
			},
			wantUDP: "yes",
		},
		{
			name: "ipv6 stun silent over a live relay",
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				return "", proxyIPv6UDPNoError{error: errors.New("stun timeout")}
			},
			wantUDP: "no",
		},
		{
			name: "ipv6 stun inconclusive stays unknown",
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				return "", errors.New("stun timeout")
			},
			wantUDP: "unknown",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var udpStageCalls atomic.Int32
			store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
				// relay opened, IPv4 STUN silent: relayUnavailable is false
				return proxyUDPResult{Status: proxyUDPNoRelay}
			})
			store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
				dials := proxyIPv6Dials{
					connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
						return 0x00, nil
					},
					tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
						return "2001:db8::1", nil
					},
					udpExit: func(ctx context.Context, s *connect.ProxySettings) (string, error) {
						udpStageCalls.Add(1)
						return tc.udpExit(ctx, s)
					},
				}
				return runProxyIPv6Stage(ctx, s, prev, at, dials)
			}
			res := store.Check(withIPv6Sweep(context.Background()), settings, now)
			if res.Status != proxyUDPNoRelay {
				t.Fatalf("IPv4 UDP status = %v, want no_relay", res.Status)
			}
			if udpStageCalls.Load() != 1 {
				t.Fatalf("Stage 3 udpExit called %d times, want 1", udpStageCalls.Load())
			}
			v6cov := store.ipv6Coverage([]string{settings.Key()}, now)
			if v6cov.Yes != 1 {
				t.Fatalf("ipv6Coverage = %+v, want Yes=1", v6cov)
			}
			detail := store.detailFor(settings.Key(), now)
			if detail.IPv6UDP != tc.wantUDP {
				t.Fatalf("IPv6 UDP = %q, want %q (detail %+v)", detail.IPv6UDP, tc.wantUDP, detail)
			}
			switch tc.wantUDP {
			case "yes":
				if v6cov.UDPYes != 1 || v6cov.UDPNo != 0 || v6cov.UDPUnknown != 0 {
					t.Fatalf("ipv6Coverage = %+v, want UDPYes=1 only", v6cov)
				}
			case "no":
				if v6cov.UDPNo != 1 || v6cov.UDPYes != 0 || v6cov.UDPUnknown != 0 {
					t.Fatalf("ipv6Coverage = %+v, want UDPNo=1 only", v6cov)
				}
			case "unknown":
				if v6cov.UDPUnknown != 1 || v6cov.UDPYes != 0 || v6cov.UDPNo != 0 {
					t.Fatalf("ipv6Coverage = %+v, want UDPUnknown=1 only", v6cov)
				}
			}
		})
	}
}

func TestOption1Stage3UDPAssociateRefusalProducesUDPNo(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	for _, replyCode := range []byte{0x02, 0x07, 0x08} {
		for _, tcpFails := range []bool{false, true} {
			name := "reply_" + string('0'+replyCode)
			if tcpFails {
				name += "_no_tcp_exit"
			}
			t.Run(name, func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				go func() {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					defer conn.Close()
					var greet [3]byte
					if _, err := io.ReadFull(conn, greet[:]); err != nil {
						return
					}
					_, _ = conn.Write([]byte{5, 0})
					var req [10]byte
					if _, err := io.ReadFull(conn, req[:]); err != nil {
						return
					}
					_, _ = conn.Write([]byte{5, replyCode, 0, 1, 0, 0, 0, 0, 0, 0})
				}()

				settings := &connect.ProxySettings{Network: "tcp", Address: ln.Addr().String()}
				tcpExit := func(context.Context, *connect.ProxySettings) (string, error) {
					return "2001:db8::1", nil
				}
				if tcpFails {
					tcpExit = func(context.Context, *connect.ProxySettings) (string, error) {
						return "", errors.New("TCP exit lookup failed")
					}
				}
				dials := proxyIPv6Dials{
					connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
						return 0x00, nil
					},
					tcpExit: tcpExit,
					udpExit: proxyIPv6STUNExit,
				}
				res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
				if !ok {
					t.Fatal("stage reported no measurement")
				}
				if res.Status != proxyIPv6Yes || res.UDP != "no" {
					t.Fatalf("got %+v, want status=yes udp=no", res)
				}
			})
		}
	}
}

func TestOption1Stage3RelaxedSourceIPAcceptsMatchingPortAndTxID(t *testing.T) {
	dst := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}
	pc := &ipv6STUNPacketConn{
		mapped: net.ParseIP("2001:db8::42"),
		source: &net.UDPAddr{IP: net.ParseIP("2001:db8::99"), Port: 3478},
	}
	exit, err := proxyIPv6UDPExit(context.Background(), pc, dst)
	if err != nil || exit != "2001:db8::42" {
		t.Fatalf("got %q, %v; want 2001:db8::42, nil", exit, err)
	}
}

func TestOption1BackoffScheduleTable(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		status proxyIPv6Status
		udp    string
		tcp    string
		udpIP  string
		want   []time.Duration
	}{
		{
			name:   "yes with udp unknown",
			status: proxyIPv6Yes,
			udp:    "unknown",
			tcp:    "2001:db8::1",
			want:   []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 12 * time.Hour, 12 * time.Hour},
		},
		{
			name:   "yes with udp no",
			status: proxyIPv6Yes,
			udp:    "no",
			tcp:    "2001:db8::1",
			want:   []time.Duration{6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 72 * time.Hour, 72 * time.Hour},
		},
		{
			name:   "yes with udp yes",
			status: proxyIPv6Yes,
			udp:    "yes",
			tcp:    "2001:db8::1",
			udpIP:  "2001:db8::1",
			want:   []time.Duration{12 * time.Hour, 24 * time.Hour, 48 * time.Hour, 96 * time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour},
		},
		{
			name:   "ipv6 no",
			status: proxyIPv6No,
			udp:    "unknown",
			want:   []time.Duration{24 * time.Hour, 48 * time.Hour, 96 * time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour},
		},
		{
			name:   "ipv6 unknown",
			status: proxyIPv6Unknown,
			udp:    "unknown",
			want:   []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 12 * time.Hour, 12 * time.Hour},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var r proxyIPv6Result
			cur := now
			for i, want := range tc.want {
				r = r.measured(cur, tc.status, tc.udp, tc.tcp, tc.udpIP)
				if r.Interval != want {
					t.Fatalf("step %d: interval = %s, want %s", i, r.Interval, want)
				}
				cur = cur.Add(want)
			}
		})
	}

	// Transition from yes/no (at 72h) to yes/yes resets to 12h.
	r := proxyIPv6Result{Status: proxyIPv6Yes, UDP: "no", TCPExit: "2001:db8::1", At: now, Interval: 72 * time.Hour}
	r = r.measured(now.Add(72*time.Hour), proxyIPv6Yes, "yes", "2001:db8::1", "2001:db8::1")
	if r.Interval != 12*time.Hour {
		t.Fatalf("yes/no -> yes/yes interval = %s, want 12h", r.Interval)
	}
}

func TestOption1SnapshotCoverageAndGateInvariants(t *testing.T) {
	enableOption1IPv6Probe(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.10:1080"}

	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.1", UDPExit: "198.51.100.1"}
	})
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		return prev.measured(at, proxyIPv6Yes, "no", "2001:db8::1", ""), true
	}

	store.Check(withIPv6Sweep(context.Background()), settings, now)

	cov := store.ipv6Coverage([]string{settings.Key()}, now)
	if cov.Yes != 1 || cov.UDPNo != 1 || cov.UDPYes != 0 || cov.UDPUnknown != 0 {
		t.Fatalf("coverage = %+v, want Yes=1 UDPNo=1", cov)
	}
	if store.ipv6UDPAllowed(settings.Key(), now) {
		t.Fatal("ipv6UDPAllowed must refuse udp == no")
	}

	// Dual-stack gate must not start IPv6 transport when IPv4 UDP is ok and IPv6 UDP is no.
	udpRes, v6Res, state := store.measurement(settings.Key(), now)
	if state == measurementMissing || v6Res.Status != proxyIPv6Yes || v6Res.UDP != "no" {
		t.Fatalf("unexpected measurement: state=%v udp=%+v v6=%+v", state, udpRes, v6Res)
	}
	var gate proxyIPv6Gate
	if start, stop := gate.observe(now, udpRes, v6Res); start || stop {
		t.Fatalf("gate observe 1 = (%v, %v), want (false, false)", start, stop)
	}
	if start, stop := gate.observe(now.Add(6*time.Hour), udpRes, v6Res); start || stop {
		t.Fatalf("gate observe 2 = (%v, %v), want (false, false)", start, stop)
	}
}

func TestOption1StateFileRoundTripOldFormat(t *testing.T) {
	enableOption1IPv6Probe(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy_udp_state.json")

	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.20:1080"}
	// Write an old-format state file (v2 JSON without any new fields).
	oldJSON := map[string]any{
		"version": 2,
		"entries": []map[string]any{
			{
				"key":      udpPersistKey(settings.Key()),
				"status":   int(proxyUDPOK),
				"at":       now.Add(-30 * time.Minute),
				"tcp_exit": "198.51.100.20",
				"udp_exit": "198.51.100.20",
				"ipv6": map[string]any{
					"status":   "yes",
					"source":   "measured",
					"udp":      "unknown",
					"tcp_exit": "2001:db8::20",
					"at":       now.Add(-90 * time.Minute),
					"interval": int64(time.Hour),
				},
			},
		},
	}
	raw, err := json.Marshal(oldJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}

	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.20", UDPExit: "198.51.100.20"}
	})
	store.enablePersistence(path, now)

	// Old record loads cleanly and is visible in coverage.
	cov := store.ipv6Coverage([]string{settings.Key()}, now)
	if cov.Yes != 1 || cov.UDPUnknown != 1 {
		t.Fatalf("loaded old state coverage = %+v, want Yes=1 UDPUnknown=1", cov)
	}

	// Update to udp == "no" and persist; reload in a fresh store.
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		return prev.measured(at, proxyIPv6Yes, "no", "2001:db8::20", ""), true
	}
	store.Check(withIPv6Sweep(context.Background()), settings, now)
	store.flushPersist()

	reloaded := newProxyUDPCheckStore(nil)
	reloaded.enablePersistence(path, now.Add(time.Minute))
	cov2 := reloaded.ipv6Coverage([]string{settings.Key()}, now.Add(time.Minute))
	if cov2.Yes != 1 || cov2.UDPNo != 1 {
		t.Fatalf("reloaded coverage = %+v, want Yes=1 UDPNo=1", cov2)
	}

	// The state file schema must keep exactly the fields it always had: new
	// in-memory evidence fields must never be serialized.
	stateRaw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(stateRaw, &file); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	if got, want := keys(file), []string{"entries", "scan_start", "version"}; !slices.Equal(got, want) {
		t.Fatalf("state file keys = %v, want %v", got, want)
	}
	entries, _ := file["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("state file entries = %d, want 1", len(entries))
	}
	entry, _ := entries[0].(map[string]any)
	if got, want := keys(entry), []string{"at", "ipv6", "key", "scan_ipv6_at", "scan_udp_at", "status", "tcp_exit", "udp_exit"}; !slices.Equal(got, want) {
		t.Fatalf("entry keys = %v, want %v", got, want)
	}
	v6, _ := entry["ipv6"].(map[string]any)
	if got, want := keys(v6), []string{"at", "interval", "source", "status", "tcp_exit", "udp"}; !slices.Equal(got, want) {
		t.Fatalf("ipv6 keys = %v, want %v", got, want)
	}
}

// The IPv4 UDP verdicts come from the real check against loopback proxies, not
// canned results: ok, associate refusal, exit mismatch and unknown tcp exit.
func TestOption1IPv4UDPUnchanged(t *testing.T) {
	cases := []struct {
		name             string
		refuseUDP        bool
		tcpExitBody      string
		want             proxyUDPStatus
		wantRelayUnavail bool
	}{
		{"ok", false, "127.0.0.1", proxyUDPOK, false},
		{"no_relay", true, "", proxyUDPNoRelay, true},
		{"mismatch", false, "203.0.113.77", proxyUDPExitMismatch, false},
		{"unknown", false, "", proxyUDPUnknown, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withUdpCheckTargets(t, startFakeStun(t))
			server := startFakeSocks5(t, "", "", tc.refuseUDP)
			server.tcpExitBody = tc.tcpExitBody
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			got := checkProxyUDP(ctx, proxySettingsFor(server))
			if got.Status != tc.want {
				t.Fatalf("status = %v, want %v (err=%v)", got.Status, tc.want, got.Err)
			}
			if got.relayUnavailable != tc.wantRelayUnavail {
				t.Fatalf("relayUnavailable = %v, want %v", got.relayUnavailable, tc.wantRelayUnavail)
			}
		})
	}
}
