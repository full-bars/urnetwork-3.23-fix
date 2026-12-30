package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/urnetwork/connect"
)

func TestUserAuthPasswordPromptsWhenMissingOrEmpty(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		prompt bool
		want   string
	}{
		{"absent", []string{"auth", "--user_auth=alice"}, true, "typed"},
		{"empty", []string{"auth", "--user_auth=alice", "--password="}, true, "typed"},
		{"given", []string{"auth", "--user_auth=alice", "--password=flag"}, false, "flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompted := false
			got, err := userAuthPassword(mustParseArgs(t, tc.args...), func() ([]byte, error) {
				prompted = true
				return []byte("typed"), nil
			})
			if err != nil || got != tc.want || prompted != tc.prompt {
				t.Fatalf("got %q prompted=%v err=%v", got, prompted, err)
			}
		})
	}
}

func TestUserAuthPasswordWithoutATerminal(t *testing.T) {
	notATerminal := errors.New("inappropriate ioctl for device")
	_, err := userAuthPassword(mustParseArgs(t, "auth", "--user_auth=alice"), func() ([]byte, error) {
		return nil, notATerminal
	})
	if !errors.Is(err, notATerminal) || !strings.Contains(err.Error(), "--password=") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseMaxMemoryOption(t *testing.T) {
	if got, err := parseMaxMemoryOption(mustParseArgs(t, "provide")); err != nil || got != 0 {
		t.Fatalf("absent: %d %v", got, err)
	}
	if got, err := parseMaxMemoryOption(mustParseArgs(t, "provide", "--max-memory=512mib")); err != nil || got != 512*1024*1024 {
		t.Fatalf("512mib: %d %v", got, err)
	}
	if _, err := parseMaxMemoryOption(mustParseArgs(t, "provide", "--max-memory=bogus")); err == nil || !strings.Contains(err.Error(), "512mib") {
		t.Fatalf("bogus: %v", err)
	}
}

func TestRamLogReadFailureNamesTheRealCause(t *testing.T) {
	_, missing := readSHMLog(filepath.Join(t.TempDir(), "absent.log"), 0)
	if got := ramLogReadFailure("x.log", missing); !strings.Contains(got, "URNETWORK_RAMLOGS=1") {
		t.Fatalf("missing: %s", got)
	}
	denied := &fs.PathError{Op: "open", Path: "x.log", Err: os.ErrPermission}
	for _, err := range []error{denied, errors.New("input/output error")} {
		got := ramLogReadFailure("x.log", err)
		if strings.Contains(got, "RAMLOGS") || !strings.Contains(got, err.Error()) {
			t.Fatalf("%v: %s", err, got)
		}
	}
}

func TestCheckPoolClaimRefusesMalformedAnswers(t *testing.T) {
	good := func() *connect.SnPoolClaimResult {
		return &connect.SnPoolClaimResult{
			NoId:       []byte{1},
			Coldkey:    make([]byte, 32),
			PayoutRoot: make([]byte, 32),
			ShareBps:   1,
			Proof:      [][]byte{make([]byte, 32)},
		}
	}
	if err := checkPoolClaim(good()); err != nil {
		t.Fatal(err)
	}
	if err := checkPoolClaim(nil); err == nil {
		t.Fatal("a nil claim passed")
	}
	for name, spoil := range map[string]func(*connect.SnPoolClaimResult){
		"no no_id":       func(c *connect.SnPoolClaimResult) { c.NoId = nil },
		"long no_id":     func(c *connect.SnPoolClaimResult) { c.NoId = make([]byte, 33) },
		"coldkey":        func(c *connect.SnPoolClaimResult) { c.Coldkey = make([]byte, 31) },
		"payout root":    func(c *connect.SnPoolClaimResult) { c.PayoutRoot = nil },
		"negative share": func(c *connect.SnPoolClaimResult) { c.ShareBps = -1 },
		"proof":          func(c *connect.SnPoolClaimResult) { c.Proof = append(c.Proof, []byte{1}) },
	} {
		claim := good()
		spoil(claim)
		if err := checkPoolClaim(claim); err == nil {
			t.Errorf("%s passed", name)
		}
	}
}

// The whole claim command against a local API stub.
func TestClaimExitsCleanly(t *testing.T) {
	answer := func(epoch, claim string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/sn/epoch"):
				fmt.Fprint(w, epoch)
			default:
				fmt.Fprint(w, claim)
			}
		}
	}
	for _, tc := range []struct {
		name, epoch, claim, want string
		args                     []string
	}{
		{"bad epoch flag", "", "", "--epoch=bad is not an epoch number", []string{"--epoch=bad"}},
		{"no finished epoch", `{"epoch":0}`, "", "no finished epoch", nil},
		{"bad epoch answer", `not json`, "", "could not read the current epoch", nil},
		{"bad claim answer", "", `not json`, "could not read the claim for epoch 1", []string{"--epoch=1"}},
		{"malformed claim", "", `{"epoch":1}`, "no no_id", []string{"--epoch=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(answer(tc.epoch, tc.claim))
			defer server.Close()
			home := t.TempDir()
			token := filepath.Join(home, "client.jwt")
			jwt := claimTestJwt(t, gojwt.MapClaims{"client_id": "abc", "exp": time.Now().Add(time.Hour).Unix()})
			if err := os.WriteFile(token, []byte(jwt), 0600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"claim", "--provider-jwt=" + token, "--api_url=" + server.URL}, tc.args...)
			requireCleanExit(t, runProviderChild(t, home, args, 2*time.Minute), tc.want)
		})
	}
}
