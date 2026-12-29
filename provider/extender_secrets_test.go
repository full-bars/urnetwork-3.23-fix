package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testExtenderSecretA = "s3cr3t-alpha-do-not-log"
const testExtenderSecretB = "s3cr3t-bravo-do-not-log"

func secretStatePath(dir string) func(string) (string, error) {
	return func(name string) (string, error) {
		return filepath.Join(dir, name), nil
	}
}

func TestParseExtenderSecretsEnv(t *testing.T) {
	got := parseExtenderSecretsEnv(" one , two\nthree,one , ,two\n")
	want := []string{"one", "two", "three"}
	if !slices.Equal(got, want) {
		t.Fatalf("parseExtenderSecretsEnv = %v, want %v", got, want)
	}
	if empty := parseExtenderSecretsEnv(" , \n"); len(empty) != 0 {
		t.Fatalf("empty env parsed to %v", empty)
	}
}

func TestParseExtenderSecretsLines(t *testing.T) {
	got := parseExtenderSecretsLines("# comment\n\n  one  \ntwo\n# another\none\n")
	want := []string{"one", "two"}
	if !slices.Equal(got, want) {
		t.Fatalf("parseExtenderSecretsLines = %v, want %v", got, want)
	}
	if empty := parseExtenderSecretsLines("# only comments\n\n"); len(empty) != 0 {
		t.Fatalf("comment-only file parsed to %v", empty)
	}
}

// Default unchanged: nothing configured leaves the extender open.
func TestLoadExtenderAllowedSecretsDefaultOpen(t *testing.T) {
	dir := t.TempDir()
	secrets, source, err := loadExtenderAllowedSecrets(func(string) string { return "" }, secretStatePath(dir))
	if err != nil {
		t.Fatalf("default load failed: %v", err)
	}
	if len(secrets) != 0 || source != "" {
		t.Fatalf("default = %v from %q, want open", secrets, source)
	}
}

func TestLoadExtenderAllowedSecretsPrecedence(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "secrets.txt")
	if err := os.WriteFile(envFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(key string) string {
		switch key {
		case extenderSecretsFileEnv:
			return envFile
		case extenderSecretsEnv:
			return "from-env"
		}
		return ""
	}

	// Env value only.
	secrets, source, err := loadExtenderAllowedSecrets(func(key string) string {
		if key == extenderSecretsEnv {
			return "from-env"
		}
		return ""
	}, secretStatePath(dir))
	if err != nil || !slices.Equal(secrets, []string{"from-env"}) || source != extenderSecretsEnv {
		t.Fatalf("env load = %v from %q, err %v", secrets, source, err)
	}

	// File env beats the value env.
	secrets, source, err = loadExtenderAllowedSecrets(env, secretStatePath(dir))
	if err != nil || !slices.Equal(secrets, []string{"from-file"}) || source != extenderSecretsFileEnv {
		t.Fatalf("file env load = %v from %q, err %v", secrets, source, err)
	}

	// State file beats both.
	stateFile := filepath.Join(dir, extenderSecretsFileName)
	if err := os.WriteFile(stateFile, []byte("from-state\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secrets, source, err = loadExtenderAllowedSecrets(env, secretStatePath(dir))
	if err != nil || !slices.Equal(secrets, []string{"from-state"}) || !strings.Contains(source, "urnet-tools") {
		t.Fatalf("state file load = %v from %q, err %v", secrets, source, err)
	}
}

// A configured source that yields no secrets fails closed instead of silently
// starting an open extender, and the error never carries a secret value.
func TestLoadExtenderAllowedSecretsFailsClosed(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, extenderSecretsFileName)
	if err := os.WriteFile(stateFile, []byte("# empty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadExtenderAllowedSecrets(func(string) string { return "" }, secretStatePath(dir)); err == nil {
		t.Fatal("empty state file did not fail closed")
	}
	if err := os.Remove(stateFile); err != nil {
		t.Fatal(err)
	}

	envEmpty := func(key string) string {
		if key == extenderSecretsEnv {
			return " , " + testExtenderSecretA
		}
		return ""
	}
	// " , <secret>" has one secret: accepted, and the value itself is not in the error path.
	if secrets, _, err := loadExtenderAllowedSecrets(envEmpty, secretStatePath(dir)); err != nil || !slices.Equal(secrets, []string{testExtenderSecretA}) {
		t.Fatalf("env with one real secret = %v, %v", secrets, err)
	}
	if _, _, err := loadExtenderAllowedSecrets(func(key string) string {
		if key == extenderSecretsEnv {
			return " , \n "
		}
		return ""
	}, secretStatePath(dir)); err == nil {
		t.Fatal("env with separators only did not fail closed")
	}

	missing := filepath.Join(dir, "missing.txt")
	_, _, err := loadExtenderAllowedSecrets(func(key string) string {
		if key == extenderSecretsFileEnv {
			return missing
		}
		return ""
	}, secretStatePath(dir))
	if err == nil || !strings.Contains(err.Error(), extenderSecretsFileEnv) {
		t.Fatalf("missing file env err = %v", err)
	}
}

func TestLoadExtenderAllowedSecretsBoundedFile(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", extenderSecretsMaxFileBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := loadExtenderAllowedSecrets(func(key string) string {
		if key == extenderSecretsFileEnv {
			return big
		}
		return ""
	}, secretStatePath(dir))
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize secret file err = %v", err)
	}
	// The error must not leak any bytes of the oversize content.
	if strings.Contains(err.Error(), "xxxx") {
		t.Fatalf("error leaked file content: %v", err)
	}
}

func TestLoadExtenderAllowedSecretsStateFileReadError(t *testing.T) {
	dir := t.TempDir()
	// A directory at the state file path is not a regular file: fail closed.
	if err := os.Mkdir(filepath.Join(dir, extenderSecretsFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadExtenderAllowedSecrets(func(string) string { return "" }, secretStatePath(dir)); err == nil {
		t.Fatal("unreadable state file did not fail closed")
	}
}
