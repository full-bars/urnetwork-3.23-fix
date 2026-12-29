package connect

import "testing"

func TestRegionalControlPresetsCarryRecordedFormats(t *testing.T) {
	for _, country := range []string{"cn", "ru"} {
		v4, v6 := RegionalControlDohUrls(country)
		if len(v4)+len(v6) == 0 {
			t.Fatalf("%s has no presets", country)
		}
		settings := ControlDohSettings(v4, v6)
		for _, family := range []int{4, 6} {
			for _, server := range remoteDohServers(settings, family) {
				for _, preset := range regionalControlDohServers {
					if preset.CountryCode == country && (server.Url == preset.DohUrlIpv4 || server.Url == preset.DohUrlIpv6) && server.Format != preset.Format {
						t.Errorf("%s format %q, want %q", server.Url, server.Format, preset.Format)
					}
				}
			}
		}
	}
	for _, preset := range regionalControlDohServers {
		if preset.Format != DohFormatWire {
			t.Errorf("%s has undocumented format %q", preset.Name, preset.Format)
		}
	}
}

func TestDohServerSiblingsIncludesTaggedLists(t *testing.T) {
	settings := &DnsResolverSettings{
		RemoteDohServersIpv4: []DohServer{{Url: "https://1.1.1.1/dns-query", Format: DohFormatJson}},
		RemoteDohServersIpv6: []DohServer{{Url: "https://[2606:4700:4700::1111]/dns-query", Format: DohFormatJson}},
		LocalDohServersIpv4:  []DohServer{{Url: "https://192.0.2.1/dns-query", Format: DohFormatWire}},
		LocalDohUrlsIpv6:     []string{"https://[2001:db8::1]/dns-query"},
	}
	siblings := dohServerSiblings(settings)
	for a, b := range map[string]string{
		"https://1.1.1.1/dns-query": "https://[2606:4700:4700::1111]/dns-query",
	} {
		if siblings[a] != b || siblings[b] != a {
			t.Errorf("sibling pair %s / %s missing: %v", a, b, siblings)
		}
	}
	if siblings["https://192.0.2.1/dns-query"] != "" || siblings["https://[2001:db8::1]/dns-query"] != "" {
		t.Fatalf("tagged and legacy endpoints incorrectly paired: %v", siblings)
	}
	ordered := dohServerUrls(localDohServers(&DohSettings{DnsResolverSettings: settings}, 0))
	waves := dohLaunchWaves(ordered, siblings)
	if len(waves) != 2 || len(waves[0]) != 1 || len(waves[1]) != 1 {
		t.Fatalf("mixed lists unexpectedly share a launch wave: %v", waves)
	}
}

func TestInternalDohSettingsCopiesTaggedServers(t *testing.T) {
	settings := DefaultDohSettings()
	settings.DnsResolverSettings = &DnsResolverSettings{
		RemoteDohServersIpv4: []DohServer{{Url: "remote4"}},
		RemoteDohServersIpv6: []DohServer{{Url: "remote6"}},
		LocalDohServersIpv4:  []DohServer{{Url: "local4"}},
		LocalDohServersIpv6:  []DohServer{{Url: "local6"}},
	}
	copied := internalDohSettings(settings, nil).DnsResolverSettings
	for _, list := range [][]DohServer{copied.RemoteDohServersIpv4, copied.RemoteDohServersIpv6, copied.LocalDohServersIpv4, copied.LocalDohServersIpv6} {
		list[0].Url = "changed"
	}
	for _, list := range [][]DohServer{settings.DnsResolverSettings.RemoteDohServersIpv4, settings.DnsResolverSettings.RemoteDohServersIpv6, settings.DnsResolverSettings.LocalDohServersIpv4, settings.DnsResolverSettings.LocalDohServersIpv6} {
		if list[0].Url == "changed" {
			t.Fatal("internal settings share a tagged server slice")
		}
	}
}

func TestControlDohWirePresetsAndCustomJSON(t *testing.T) {
	const wire = "https://77.88.8.8/dns-query"
	const custom = "https://192.0.2.99/dns-query"
	const defaultURL = "https://1.1.1.1/dns-query"
	const defaultWire = "https://9.9.9.10/dns-query"
	settings := ControlDohSettings([]string{wire, custom, defaultURL, defaultWire}, nil)
	seen := map[string][]DohFormat{}
	for _, server := range remoteDohServers(settings, 4) {
		seen[server.Url] = append(seen[server.Url], server.Format)
	}
	for url, want := range map[string]DohFormat{wire: DohFormatWire, custom: DohFormatJson, defaultURL: DohFormatWire, defaultWire: DohFormatWire} {
		if got := seen[url]; len(got) != 1 || got[0] != want {
			t.Errorf("%s formats %v, want one %s", url, got, want)
		}
		if settings.ServerStatsSeed[url] != dohSeedMaxScore {
			t.Errorf("%s was not seeded", url)
		}
	}
}

func TestControlDohDefaultPortKeepsPresetFormat(t *testing.T) {
	const preset = "https://77.88.8.8:443/dns-query"
	const customPort = "https://77.88.8.8:8443/dns-query"
	const defaultPort = "https://9.9.9.10:443/dns-query"
	settings := ControlDohSettings([]string{preset, customPort, defaultPort, "https://9.9.9.10/dns-query"}, nil)
	formats := map[string]DohFormat{}
	for _, server := range remoteDohServers(settings, 4) {
		formats[server.Url] = server.Format
	}
	if formats[preset] != DohFormatWire || formats[customPort] != DohFormatJson || formats[defaultPort] != DohFormatWire {
		t.Fatalf("unexpected formats: %v", formats)
	}
	if _, duplicate := formats["https://9.9.9.10/dns-query"]; duplicate {
		t.Fatal("equivalent default URL was not deduplicated")
	}
	if settings.ServerStatsSeed[preset] != dohSeedMaxScore || settings.ServerStatsSeed[defaultPort] != dohSeedMaxScore {
		t.Fatal("original URLs were not seeded")
	}
}

func TestControlDohDefaultPortKeepsFamilyAndWave(t *testing.T) {
	for _, tc := range []struct{ v4, v6 string }{
		{"https://1.1.1.1:443/dns-query", "https://[2606:4700:4700::1111]/dns-query"},
		{"https://1.1.1.1/dns-query", "https://[2606:4700:4700::1111]:443/dns-query"},
		{"https://1.1.1.1:443/dns-query", "https://[2606:4700:4700::1111]:443/dns-query"},
	} {
		settings := ControlDohSettings([]string{tc.v4}, []string{tc.v6})
		ordered := dohServerUrls(remoteDohServers(settings, 0))
		if len(ordered) < 2 || ordered[0] != tc.v4 || ordered[1] != tc.v6 {
			t.Fatalf("v4 %s v6 %s: order %v", tc.v4, tc.v6, ordered)
		}
		waves := dohLaunchWaves(ordered, dohServerSiblings(settings.DnsResolverSettings))
		if len(waves) == 0 || len(waves[0]) != 2 || waves[0][0] != tc.v4 || waves[0][1] != tc.v6 {
			t.Fatalf("v4 %s v6 %s: waves %v", tc.v4, tc.v6, waves)
		}
		if settings.ServerStatsSeed[tc.v4] != dohSeedMaxScore || settings.ServerStatsSeed[tc.v6] != dohSeedMaxScore {
			t.Fatalf("original URL seeds missing: %v", settings.ServerStatsSeed)
		}
	}
	settings := ControlDohSettings([]string{"https://1.1.1.1:443/dns-query"}, nil)
	ordered := dohServerUrls(remoteDohServers(settings, 0))
	if len(ordered) < 2 || ordered[0] != "https://1.1.1.1:443/dns-query" || ordered[1] != "https://[2606:4700:4700::1111]/dns-query" {
		t.Fatalf("selected v4 lost the default v6 sibling: %v", ordered)
	}
}

func TestBuiltInDohServerSettingsDropsTaggedCustomServers(t *testing.T) {
	settings := ControlDohSettings([]string{"https://77.88.8.8/dns-query"}, nil)
	settings.DnsResolverSettings.RemoteDohServersIpv6 = []DohServer{{Url: "custom-v6", Format: DohFormatWire}}
	settings.DnsResolverSettings.LocalDohServersIpv4 = []DohServer{{Url: "custom-local4", Format: DohFormatWire}}
	settings.DnsResolverSettings.LocalDohServersIpv6 = []DohServer{{Url: "custom-local6", Format: DohFormatWire}}
	builtIn := builtInDohServerSettings(settings)
	defaults := DefaultDohSettings()
	for _, family := range []int{4, 6} {
		got, want := remoteDohServers(builtIn, family), remoteDohServers(defaults, family)
		if len(got) != len(want) {
			t.Fatalf("IPv%d servers = %v, want %v", family, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("IPv%d servers = %v, want %v", family, got, want)
			}
		}
		if got := localDohServers(builtIn, family); len(got) != 0 {
			t.Fatalf("IPv%d custom local servers retained: %v", family, got)
		}
	}
	if builtIn.ServerStatsSeed != nil {
		t.Fatal("custom server seeds retained")
	}
}
