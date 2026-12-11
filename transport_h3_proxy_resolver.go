package connect

// proxyH3DohSettings creates an isolated resolver configuration whose only
// name lookup path is remote DoH over the strategy's proxy stream dialer.
// The returned settings are not enough to enable H3: the caller must also
// enforce the slot's UDP verdict and own the packet endpoint.
func proxyH3DohSettings(strategy *ClientStrategy) *DohSettings {
	if strategy == nil || strategy.ConnectSettings().ProxySettings == nil {
		return nil
	}
	settings := internalDohSettings(strategy.DohSettings(), nil)
	settings.DnsResolverSettings.EnableRemoteDoh = true
	settings.DnsResolverSettings.EnableLocalDoh = false
	settings.DnsResolverSettings.EnableRemoteDns = false
	settings.DnsResolverSettings.EnableLocalDns = false
	settings.BootstrapPlainDnsDomains = nil
	settings.DialContextSettings = &DialContextSettings{
		DialContext: strategy.ConnectSettings().DialContext,
	}
	return settings
}
