package main

import (
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
)

// forwardTo accepts on addr and copies each connection to target, as
// `tailscale serve` does for a tailnet port.
func forwardTo(t *testing.T, addr string, target string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				out, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer out.Close()
				go io.Copy(out, conn)
				io.Copy(conn, out)
			}()
		}
	}()
}

func startMetricsBehind(t *testing.T, other func(tailnetAddr string, loopbackAddr string)) string {
	t.Helper()
	skipWithoutLoopbackAlias(t, "127.0.0.2")
	ts := netip.MustParseAddr("127.0.0.2")
	port := stubMetricsAuto(t, func() []netip.Addr { return []netip.Addr{ts} })
	tailnetAddr := net.JoinHostPort("127.0.0.2", strconv.Itoa(port))
	other(tailnetAddr, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	return captureTlog(t, func() {
		ln, err := listenMetrics(0)
		if err != nil {
			t.Fatal(err)
		}
		serveMetrics(ln)
		ln.(*metricsMultiListener).probes.Wait()
		if err := stopMetrics(); err != nil {
			t.Fatal(err)
		}
		ClearCoordinatorClosers()
	})
}

// A tailnet port that another program forwards back here is served already:
// the line must not read as a failure.
func TestMetricsReachableThroughAForwarder(t *testing.T) {
	out := startMetricsBehind(t, func(tailnetAddr string, loopbackAddr string) {
		forwardTo(t, tailnetAddr, loopbackAddr)
	})
	if !strings.Contains(out, "is already reachable through another program") {
		t.Fatalf("no forwarded line: %s", out)
	}
	if strings.Contains(out, "could not serve /metrics") {
		t.Fatalf("reported a failure: %s", out)
	}
}

// Another program that answers /metrics itself is not this process.
func TestMetricsPortHeldByAnotherProgram(t *testing.T) {
	out := startMetricsBehind(t, func(tailnetAddr string, loopbackAddr string) {
		ln, err := net.Listen("tcp", tailnetAddr)
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "urnet_info{version=\"other\"} 1\n")
		})}
		go server.Serve(ln)
		t.Cleanup(func() { server.Close() })
	})
	if !strings.Contains(out, "could not serve /metrics on Tailscale address") {
		t.Fatalf("no failure line: %s", out)
	}
	if strings.Contains(out, "already reachable") {
		t.Fatalf("claimed another program as this process: %s", out)
	}
}

// A redirect to loopback cannot prove the tailnet endpoint forwards remote
// scrapes here: the loopback handler would see the probe while a remote
// scraper would not.
func TestMetricsRedirectToLoopbackIsNotForwarded(t *testing.T) {
	out := startMetricsBehind(t, func(tailnetAddr string, loopbackAddr string) {
		ln, err := net.Listen("tcp", tailnetAddr)
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://"+loopbackAddr+"/metrics", http.StatusFound)
		})}
		go server.Serve(ln)
		t.Cleanup(func() { server.Close() })
	})
	if !strings.Contains(out, "could not serve /metrics on Tailscale address") {
		t.Fatalf("no failure line: %s", out)
	}
	if strings.Contains(out, "already reachable") {
		t.Fatalf("a loopback redirect counted as forwarded: %s", out)
	}
}
