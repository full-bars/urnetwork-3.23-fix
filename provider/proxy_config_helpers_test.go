package main

import "github.com/urnetwork/connect"

// Seeding and inspection helpers for tests that do not test failures.

func readProxyConfig() *ProxyConfig {
	proxyConfig, err := loadProxyConfig()
	if err != nil {
		panic(err)
	}
	return proxyConfig
}

func writeProxyConfig(proxyConfig *ProxyConfig) {
	if err := saveProxyConfig(proxyConfig); err != nil {
		panic(err)
	}
}

func readProxySettings() []*connect.ProxySettings {
	settings, err := loadProxySettings()
	if err != nil {
		panic(err)
	}
	return settings
}
