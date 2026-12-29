package main

import (
	"testing"

	"github.com/urnetwork/connect"
)

func TestProxyHealthDisplayCountsExcludeDirect(t *testing.T) {
	directBW := &connect.ProxyBandwidth{}
	directBW.Clients.Store(2)
	p1BW := &connect.ProxyBandwidth{}
	p1BW.Clients.Store(1)
	p2BW := &connect.ProxyBandwidth{}
	report := connect.ProxyHealthReport{
		Up:       2, // direct and p1
		Dead:     []string{"proxy[0] (direct) auth:1", "proxy[9] (p2) timeout:2"},
		Degraded: []string{"proxy[0] (direct)", "proxy[10] (p3)"},
		Held: []connect.HeldProxy{
			{Entry: "proxy[0] (direct)"},
			{Entry: "proxy[11] (p4)"},
		},
		Recovered:         []connect.ProxyEvent{{Index: 0, Address: "direct"}, {Index: 1, Address: "p1"}},
		NewlyDegraded:     []connect.ProxyEvent{{Index: 0, Address: "direct"}, {Index: 1, Address: "p1"}},
		LifetimeRecovered: 5,
		LifetimeLost:      4,
		Bandwidth: map[string]*connect.ProxyBandwidth{
			"proxy[0] (direct)": directBW,
			"proxy[1] (p1)":     p1BW,
			"proxy[9] (p2)":     p2BW,
		},
	}
	health := map[string]connect.ProxyHealthStatus{
		directProxyKey: {Health: "up"},
		"p1":           {Health: "up"},
		"p2":           {Health: "dead"},
	}
	var d proxyHealthDisplay
	c := d.counts(report, health)
	if c.up != 1 || c.dead != 1 || c.degraded != 1 || c.held != 1 {
		t.Fatalf("counts = up %d dead %d degraded %d held %d, want 1/1/1/1", c.up, c.dead, c.degraded, c.held)
	}
	if c.recovered != 1 || c.lost != 1 || c.lifetimeRecovered != 4 || c.lifetimeLost != 3 {
		t.Fatalf("transitions = recovered %d lost %d lifetime %d/%d, want 1/1/4/3",
			c.recovered, c.lost, c.lifetimeRecovered, c.lifetimeLost)
	}
	if c.serving != 1 || c.clients != 3 {
		t.Fatalf("traffic = serving %d clients %d, want 1/3", c.serving, c.clients)
	}

	// A second direct transition is also kept out of the proxy lifetime totals.
	report.Recovered = []connect.ProxyEvent{{Index: 0, Address: "direct"}, {Index: 2, Address: "p2"}}
	report.NewlyDegraded = nil
	report.LifetimeRecovered = 6
	report.LifetimeLost = 4
	c = d.counts(report, health)
	if c.recovered != 1 || c.lifetimeRecovered != 4 || c.lost != 0 || c.lifetimeLost != 3 {
		t.Fatalf("second tick = recovered %d/%d lost %d/%d, want 1/4 0/3",
			c.recovered, c.lifetimeRecovered, c.lost, c.lifetimeLost)
	}
}

func TestWithoutDirectLists(t *testing.T) {
	entries := withoutDirectEntries([]string{"proxy[0] (direct) auth:1", "proxy[1] (p1)"})
	if len(entries) != 1 || entries[0] != "proxy[1] (p1)" {
		t.Fatalf("entries = %v, want only p1", entries)
	}
	held := withoutDirectHeld([]connect.HeldProxy{
		{Entry: "proxy[0] (direct)"},
		{Entry: "proxy[1] (p1)"},
	})
	if len(held) != 1 || held[0].Entry != "proxy[1] (p1)" {
		t.Fatalf("held = %v, want only p1", held)
	}
}

func TestProxyClientsAndServingExcludesDirect(t *testing.T) {
	direct := &connect.ProxyBandwidth{}
	direct.Clients.Store(3)
	proxyServing := &connect.ProxyBandwidth{}
	proxyServing.Clients.Store(2)
	proxyIdle := &connect.ProxyBandwidth{}
	bw := map[string]*connect.ProxyBandwidth{
		"proxy[0] (direct)": direct,
		"proxy[1] (p1)":     proxyServing,
		"proxy[2] (p2)":     proxyIdle,
	}
	clients, serving := proxyClientsAndServing(bw)
	if clients != 5 || serving != 1 {
		t.Fatalf("clients=%d serving=%d, want 5/1 (direct excluded from serving)", clients, serving)
	}
	onlyDirect := map[string]*connect.ProxyBandwidth{"proxy[0] (direct)": direct}
	clients, serving = proxyClientsAndServing(onlyDirect)
	if clients != 3 || serving != 0 {
		t.Fatalf("direct only: clients=%d serving=%d, want 3/0", clients, serving)
	}
}

func TestHasRealProxy(t *testing.T) {
	if hasRealProxy(map[string]connect.ProxyHealthStatus{directProxyKey: {Health: "up"}}) {
		t.Fatal("direct-only health map reported a real proxy")
	}
	if !hasRealProxy(map[string]connect.ProxyHealthStatus{directProxyKey: {Health: "up"}, "p1": {Health: "up"}}) {
		t.Fatal("direct plus proxy health map reported no real proxy")
	}
}
