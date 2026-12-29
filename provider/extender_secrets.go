package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// extenderSecretsEnv supplies one or more comma- or newline-separated
	// shared secrets for a private extender server. Empty leaves the extender
	// open (the default).
	extenderSecretsEnv = "URNETWORK_EXTENDER_SECRETS"
	// extenderSecretsFileEnv names a file holding one shared secret per line
	// (blank lines and # comments ignored). Takes precedence over
	// URNETWORK_EXTENDER_SECRETS.
	extenderSecretsFileEnv = "URNETWORK_EXTENDER_SECRETS_FILE"
	// extenderSecretsFileName is the state-directory file managed by
	// `urnet-tools extender secrets` (mode 0600). It is kept outside
	// provider_state.json so control-socket dumps and support bundles never
	// read or contain raw secrets.
	extenderSecretsFileName = ".provider.extender.secrets"
	// extenderSecretsMaxFileBytes bounds secret file reads.
	extenderSecretsMaxFileBytes = 64 * 1024
)

// parseExtenderSecretsLines parses newline-delimited secrets, skipping blank
// lines and # comments, trimming whitespace, and deduplicating in order.
func parseExtenderSecretsLines(raw string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// parseExtenderSecretsEnv parses comma- or newline-delimited secrets from an
// environment variable, trimming whitespace and deduplicating in order.
func parseExtenderSecretsEnv(raw string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, line := range strings.Split(raw, "\n") {
		for _, part := range strings.Split(line, ",") {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func readBoundedSecretFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, extenderSecretsMaxFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > extenderSecretsMaxFileBytes {
		return "", fmt.Errorf("file exceeds %d byte limit", extenderSecretsMaxFileBytes)
	}
	return string(data), nil
}

// loadExtenderAllowedSecrets resolves the extender server's shared secrets.
//
// Precedence, highest first:
//  1. State-directory file `.provider.extender.secrets` (`urnet-tools extender secrets`)
//  2. `URNETWORK_EXTENDER_SECRETS_FILE`
//  3. `URNETWORK_EXTENDER_SECRETS`
//  4. Default: none (open extender)
//
// Fail-closed: if a secret source is explicitly present (state file exists, or
// env/file var is set) but unreadable or yields zero secrets, an error is
// returned rather than silently starting an open extender. Errors never echo
// secret values.
func loadExtenderAllowedSecrets(
	environ func(string) string,
	statePath func(string) (string, error),
) ([]string, string, error) {
	if environ == nil {
		environ = os.Getenv
	}
	if statePath != nil {
		if path, err := statePath(extenderSecretsFileName); err == nil && path != "" {
			raw, rerr := readBoundedSecretFile(path)
			if rerr == nil {
				secrets := parseExtenderSecretsLines(raw)
				if len(secrets) == 0 {
					return nil, "", fmt.Errorf("extender secrets state file contains no secrets; clear it to run an open extender")
				}
				return secrets, "urnet-tools (state file)", nil
			}
			if !errors.Is(rerr, os.ErrNotExist) {
				return nil, "", fmt.Errorf("could not read extender secrets state file: %w", rerr)
			}
		}
	}
	if filePath := strings.TrimSpace(environ(extenderSecretsFileEnv)); filePath != "" {
		raw, err := readBoundedSecretFile(filePath)
		if err != nil {
			return nil, "", fmt.Errorf("could not read %s: %w", extenderSecretsFileEnv, err)
		}
		secrets := parseExtenderSecretsLines(raw)
		if len(secrets) == 0 {
			return nil, "", fmt.Errorf("%s contains no secrets", extenderSecretsFileEnv)
		}
		return secrets, extenderSecretsFileEnv, nil
	}
	if raw := environ(extenderSecretsEnv); raw != "" {
		secrets := parseExtenderSecretsEnv(raw)
		if len(secrets) == 0 {
			return nil, "", fmt.Errorf("%s is set but contains no secrets", extenderSecretsEnv)
		}
		return secrets, extenderSecretsEnv, nil
	}
	return nil, "", nil
}
