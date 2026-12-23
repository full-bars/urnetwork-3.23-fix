package connect

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/netip"
	"reflect"
	"runtime/debug"
)

// SecurityPolicyHash computes the provider's effective policy identity on demand.
func (self *RemoteUserNatProvider) SecurityPolicyHash() string {
	return SecurityPolicyHash(self.securityPolicy)
}

func policyBuildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
		return info.Main.Version
	}
	return ""
}

// SecurityPolicyIdentity lets a custom provider policy publish an identity
// for its effective rules. The value should change whenever enforcement
// changes and should not contain secrets.
type SecurityPolicyIdentity interface {
	SecurityPolicyHash() string
}

// SecurityPolicyHash returns a stable digest for the effective policy. The
// built-in digest includes every policy setting and the feed-generated
// tables (the CFAA blocklists and the Meta prefixes). Opaque custom policies
// may implement SecurityPolicyIdentity; the fallback identifies their
// concrete type and build, which is deliberately less authoritative but still
// detects stale binaries.
//
// The identity streams into the digest
// without copying the feed tables (securityPolicyIdentityWriter).
func SecurityPolicyHash(policy SecurityPolicy) string {
	if identity, ok := policy.(SecurityPolicyIdentity); ok {
		if value := identity.SecurityPolicyHash(); value != "" {
			return value
		}
	}
	digest := sha256.New()
	writeSecurityPolicyIdentity(digest, policy)
	return hex.EncodeToString(digest.Sum(nil))
}

// Writes what identifies the policy's effective rules to digest: for the
// built-in policy, every setting and the feed-generated
// tables; for a disabled policy its kind; for any other policy its type and
// build.
func writeSecurityPolicyIdentity(digest io.Writer, policy SecurityPolicy) {
	identity := &securityPolicyIdentityWriter{digest: digest}
	identity.writePolicy(policy)
}

// The scratch a policy identity is copied through on its way to the digest.
// Its size only sets how many writes the 400 KB of feed tables take; the
// digest is the same for any size.
const securityPolicyIdentityScratchByteCount = 1024

// Streams a policy identity into a digest through one fixed scratch buffer.
// io.WriteString copies a whole string when the writer is not an
// io.StringWriter, which a sha256 digest is not, so writing the CFAA tables
// (about 400 KB of constants) that way allocated their size again on every
// provider build, all of it garbage. Copied through the scratch, the tables
// and the Meta prefixes allocate nothing; what is left is the settings' json.
// The bytes written are exactly those io.WriteString wrote.
type securityPolicyIdentityWriter struct {
	digest  io.Writer
	scratch [securityPolicyIdentityScratchByteCount]byte
}

// Writes value through the scratch, at most a scratch at a time.
func (self *securityPolicyIdentityWriter) writeString(value string) {
	for 0 < len(value) {
		n := copy(self.scratch[:], value)
		self.digest.Write(self.scratch[:n])
		value = value[n:]
	}
}

// Writes the prefix as prefix.String() spells it, then a newline.
func (self *securityPolicyIdentityWriter) writePrefixLine(prefix netip.Prefix) {
	self.digest.Write(appendSecurityPolicyIdentityPrefixLine(self.scratch[:0], prefix))
}

// Appends prefix.String() and a newline to b. AppendTo spells a valid prefix
// as String does; the zero prefix, which AppendTo leaves empty, is spelled by
// String itself.
func appendSecurityPolicyIdentityPrefixLine(b []byte, prefix netip.Prefix) []byte {
	if prefix.IsValid() {
		b = prefix.AppendTo(b)
	} else {
		b = append(b, prefix.String()...)
	}
	return append(b, '\n')
}

func (self *securityPolicyIdentityWriter) writePolicy(policy SecurityPolicy) {
	self.writeString("urnetwork-security-policy-v1\x00")
	switch concrete := policy.(type) {
	case nil:
		self.writeString("nil")
	case *ingressSecurityPolicy:
		self.writeString("ingress\x00")
		encoded, err := json.Marshal(concrete.cfaa.settings)
		if err != nil {
			panic(err)
		}
		self.digest.Write(encoded)
		self.writeString(cfaaBlockedPrefixData)
		self.writeString(cfaaBlockedPrefix6Data)
	case *egressSecurityPolicy:
		self.writeString("builtin\x00")
		configuration := struct {
			Cfaa *CfaaSecurityPolicySettings `json:"cfaa"`
			Dmca *DmcaSecurityPolicySettings `json:"dmca"`
			Web  *WebStandardSettings        `json:"web"`
			// the provider role's guard; absent in the client role, whose
			// digest is unchanged by it
			Local *ProviderLocalSecurityPolicySettings `json:"local,omitempty"`
		}{
			Cfaa: concrete.cfaa.settings,
			Dmca: concrete.dmca.settings,
			Web:  concrete.dmca.web.settings,
		}
		if concrete.providerLocal != nil {
			configuration.Local = concrete.providerLocal.settings
		}
		encoded, err := json.Marshal(configuration)
		if err != nil {
			panic(err)
		}
		self.digest.Write(encoded)
		self.writeString("\x00cfaa4\x00")
		self.writeString(cfaaBlockedPrefixData)
		self.writeString("\x00cfaa6\x00")
		self.writeString(cfaaBlockedPrefix6Data)
		self.writeString("\x00meta\x00")
		for _, prefix := range metaNetworkPrefixes {
			self.writePrefixLine(prefix)
		}
	case *disableSecurityPolicy:
		self.writeString("disabled\x00")
	default:
		self.writeString("opaque\x00")
		self.writeString(reflect.TypeOf(policy).String())
		self.writeString("\x00")
		self.writeString(policyBuildVersion())
	}
}
