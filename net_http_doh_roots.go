package connect

import (
	"crypto/x509"
	"runtime"
	"sync"

	"golang.org/x/crypto/x509roots/fallback/bundle"
)

// dohRootCAs is the authority list of a DoH client with no TlsConfig of its
// own. nil means the system certificate store, which every host that has one
// uses. A host with none (a minimal container, some routers) gets the built-in
// copy of Mozilla's public roots, so secure DNS still works there.
//
// The built-in list belongs to DoH alone. x509.SetFallbackRoots would hand it
// to every tls client in the process.
var dohRootCAs = sync.OnceValue(func() *x509.CertPool {
	// these verify through the operating system, which always has a store
	switch runtime.GOOS {
	case "windows", "darwin", "ios":
		return nil
	}
	if pool, err := x509.SystemCertPool(); err == nil && !pool.Equal(x509.NewCertPool()) {
		return nil
	}
	roots := x509.NewCertPool()
	for root := range bundle.Roots() {
		certificate, err := x509.ParseCertificate(root.Certificate)
		if err != nil {
			continue
		}
		if root.Constraint == nil {
			roots.AddCert(certificate)
		} else {
			roots.AddCertWithConstraint(certificate, root.Constraint)
		}
	}
	// this one pool serves every DoH client of the process, and nothing adds to
	// it, so the clients verify through the DoH verified-chain cache
	processDohTlsVerifiedChainCache.addRootPool(roots)
	loggerOrDefault(nil).Infof("[doh]this host has no certificate store, secure DNS uses the built-in public roots")
	return roots
})
