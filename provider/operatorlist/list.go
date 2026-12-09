// Package operatorlist reads the machine-readable list of UR network operators
// published at https://ur.xyz/operators.yml (canonical copy: operators.yml in
// the sn repository). The list only says where each operator serves its API and
// Connect endpoints. It grants no weight, payout or registration authority:
// validators still weight only operators pinned by their signed release config,
// and each operator authenticates its own accounts and mining keys.
//
// Clients send an operator's credentials to the endpoints the list names, so
// the list is signed by the subnet owner's key (signature.go), every endpoint
// must be a name under its operator's domain, and a client pins the endpoints
// it first used for an operator (pin.go).
//
// This is the sn operatorlist package carried here so the provider binary
// verifies, pins and orders lists itself: this module pins sn as a dependency
// that moves on its own schedule, and the signature check must not wait for it.
// Behavior and tests follow sn; only the import paths differ.
package operatorlist

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

const Schema = "urnetwork-operators-v1"

// Where ur.xyz publishes the list.
const DefaultUrl = "https://ur.xyz/operators.yml"

// A list stays small; larger bytes are refused before parsing.
const MaximumBytes = 64 * 1024

const MaximumOperators = 256

// Where one operator serves its API and Connect endpoints. Domain is the
// operator's stable identity in the list and names its local state.
type Operator struct {
	Domain     string `yaml:"domain" json:"domain"`
	ApiUrl     string `yaml:"api_url" json:"api_url"`
	ConnectUrl string `yaml:"connect_url" json:"connect_url"`
}

// The published document. Operators keep their published order.
type List struct {
	Schema    string     `yaml:"schema" json:"schema"`
	Operators []Operator `yaml:"operators" json:"operators"`
}

// Strict: one bounded YAML document with known fields only, the exact schema,
// and every operator valid and unique by domain, API and Connect endpoint,
// with both endpoints under its domain. Parse does not check a signature;
// ParseSigned reads it and List.Verify checks it.
func Parse(raw []byte) (List, error) {
	if len(raw) == 0 || len(raw) > MaximumBytes {
		return List{}, fmt.Errorf("operator list must be 1 to %d bytes, got %d", MaximumBytes, len(raw))
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var list List
	if err := decoder.Decode(&list); err != nil {
		return List{}, fmt.Errorf("operator list is not valid YAML: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return List{}, errors.New("operator list must be exactly one YAML document")
	}
	if err := list.Validate(); err != nil {
		return List{}, err
	}
	return list, nil
}

func (self List) Validate() error {
	if self.Schema != Schema {
		return fmt.Errorf("operator list schema is %q, want %q", self.Schema, Schema)
	}
	if len(self.Operators) == 0 || len(self.Operators) > MaximumOperators {
		return fmt.Errorf("operator list must name 1 to %d operators, got %d", MaximumOperators, len(self.Operators))
	}
	domains := map[string]bool{}
	endpoints := map[string]string{}
	for _, operator := range self.Operators {
		if !ValidDomain(operator.Domain) {
			return fmt.Errorf("operator domain %q is not a lowercase DNS name", operator.Domain)
		}
		if domains[operator.Domain] {
			return fmt.Errorf("operator domain %q is listed twice", operator.Domain)
		}
		domains[operator.Domain] = true
		for _, endpoint := range []struct {
			name, raw, secure, plain string
		}{
			{name: "api_url", raw: operator.ApiUrl, secure: "https", plain: "http"},
			{name: "connect_url", raw: operator.ConnectUrl, secure: "wss", plain: "ws"},
		} {
			key, host, err := endpointKey(endpoint.raw, endpoint.secure, endpoint.plain)
			if err != nil {
				return fmt.Errorf("operator %s %s: %w", operator.Domain, endpoint.name, err)
			}
			// the operator's credentials go to this host, so it must be the
			// operator's own name; a literal loopback host stays on the machine
			if !LoopbackHost(host) && !HostInDomain(host, operator.Domain) {
				return fmt.Errorf("operator %s %s %q: the host %s is not %s or a name under it", operator.Domain, endpoint.name, endpoint.raw, host, operator.Domain)
			}
			if prior, ok := endpoints[key]; ok {
				return fmt.Errorf("operator %s %s %q is also used by %s", operator.Domain, endpoint.name, endpoint.raw, prior)
			}
			endpoints[key] = operator.Domain
		}
	}
	return nil
}

// Exact domain lookup.
func (self List) Operator(domain string) (Operator, bool) {
	for _, operator := range self.Operators {
		if operator.Domain == domain {
			return operator, true
		}
	}
	return Operator{}, false
}

// Whether host is domain or a name under it, compared as lowercase DNS names
// without a trailing dot. A host that merely ends in the same letters
// (evilbringyour.com for bringyour.com) is not under it.
func HostInDomain(host string, domain string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	domain = strings.TrimSuffix(strings.ToLower(domain), ".")
	return domain != "" && (host == domain || strings.HasSuffix(host, "."+domain))
}

// Lowercase labels of letters, digits and inner hyphens; at least two labels
// and a top-level label that is not all digits, so an address cannot pass.
func ValidDomain(domain string) bool {
	if len(domain) == 0 || len(domain) > 253 {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '-') {
				return false
			}
		}
	}
	top := labels[len(labels)-1]
	return strings.Trim(top, "0123456789") != ""
}

// Normalized endpoint identity and the endpoint's host. The secure scheme is
// required except for an explicit loopback host, which may use plaintext for
// local operators.
func endpointKey(raw string, secure string, plain string) (string, string, error) {
	if raw == "" {
		return "", "", errors.New("is empty")
	}
	// the signed line names every endpoint as written, between commas and
	// spaces, so neither may appear in one, nor anything unprintable
	for index := 0; index < len(raw); index++ {
		if character := raw[index]; character <= ' ' || character >= 0x7f || character == ',' {
			return "", "", fmt.Errorf("%q has a space, comma or unprintable character", raw)
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", err
	}
	if u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", fmt.Errorf("%q must be scheme://host[/path] with no credentials, query or fragment", raw)
	}
	switch u.Scheme {
	case secure:
	case plain:
		if !LoopbackHost(u.Hostname()) {
			return "", "", fmt.Errorf("%q must use %s; plaintext %s is allowed only for loopback", raw, secure, plain)
		}
	default:
		return "", "", fmt.Errorf("%q must use %s", raw, secure)
	}
	clean := strings.TrimSuffix(u.EscapedPath(), "/")
	if clean != "" && (path.Clean(clean) != clean || !strings.HasPrefix(clean, "/")) {
		return "", "", fmt.Errorf("%q has a non-canonical path", raw)
	}
	return u.Scheme + "://" + strings.ToLower(u.Host) + clean, u.Hostname(), nil
}

// Only literal loopback names qualify; DNS is never consulted, so a later
// rebinding cannot move plaintext credentials off the host.
func LoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
