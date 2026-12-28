package fleetdevice

// The reference implementation's exchange with a scripted server, recorded once
// from the reference device implementation, with fixed
// keys. The same answers must give the same requests and the same saved state,
// byte for byte: the digests, the Ed25519 signatures and the wire bodies.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect"
)

type testingVectorRequest struct {
	Method string `json:"method"`
	Url    string `json:"url"`
	Auth   string `json:"auth"`
	Body   string `json:"body"`
}

type testingVectorStep struct {
	Requests []testingVectorRequest `json:"requests"`
	State    string                 `json:"state"`
}

type testingVectors struct {
	ClientId      string            `json:"client_id"`
	NetworkId     string            `json:"network_id"`
	ClientSeed    string            `json:"client_seed"`
	ClientKey     string            `json:"client_key"`
	BindingDigest string            `json:"binding_digest"`
	Work          json.RawMessage   `json:"work"`
	ReplayWork    json.RawMessage   `json:"replay_work"`
	Binding       json.RawMessage   `json:"binding"`
	Sign          testingVectorStep `json:"sign"`
	Resend        testingVectorStep `json:"resend"`
	Replay        testingVectorStep `json:"replay"`
	Leave         testingVectorStep `json:"leave"`
	Reset         testingVectorStep `json:"reset"`
}

func TestSnFleetDeviceMatchesTheReferenceByteForByte(t *testing.T) {
	raw, err := os.ReadFile("testdata/reference-exchange-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	vectors := &testingVectors{}
	if err := json.Unmarshal(raw, vectors); err != nil {
		t.Fatal(err)
	}

	var lock sync.Mutex
	requests := []testingVectorRequest{}
	work := vectors.Work
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lock.Lock()
		defer lock.Unlock()
		if r.URL.Path == "/hello" {
			return
		}
		request := testingVectorRequest{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(body)}
		// a GET is raced over several dialers, so it can arrive more than once
		if !slices.Contains(requests, request) {
			requests = append(requests, request)
		}
		switch r.URL.Path {
		case "/sn/fleet/device":
			w.Write(work)
		case "/sn/fleet/device/signature":
			w.Write([]byte(`{"accepted":true}`))
		case "/sn/fleet/device/binding":
			w.Write(vectors.Binding)
		case "/sn/fleet/device/leave":
			w.Write([]byte(`{"left":true,"effective_epoch":7}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	token, err := gojwt.NewWithClaims(gojwt.SigningMethodNone, gojwt.MapClaims{"network_id": vectors.NetworkId, "client_id": vectors.ClientId}).SignedString(gojwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := snFleetParseHex(vectors.ClientSeed)
	if err != nil {
		t.Fatal(err)
	}
	clientId, err := connect.ParseId(vectors.ClientId)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategy(ctx, connect.DefaultClientStrategySettings())
	defer strategy.Close()
	store := &testingFleetMemoryStore{}
	device := NewSnFleetDeviceWithClientKey(NewApi(server.URL, strategy, func() string { return token }), clientId, seed, store)

	if key := device.signer.GetSnClientKey(); key != vectors.ClientKey {
		t.Fatalf("client key %s, want %s", key, vectors.ClientKey)
	}
	millis := regexp.MustCompile(`"signed_millis":\d+`)
	stripColdkeyQuery := func(rawUrl string) string {
		parsed, err := url.Parse(rawUrl)
		if err != nil {
			return rawUrl
		}
		q := parsed.Query()
		q.Del("coldkey")
		parsed.RawQuery = q.Encode()
		return parsed.RequestURI()
	}
	step := func(name string, want testingVectorStep, run func() error) {
		t.Helper()
		lock.Lock()
		requests = []testingVectorRequest{}
		lock.Unlock()
		if err := run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		lock.Lock()
		got := slices.Clone(requests)
		lock.Unlock()
		wantRequests := []testingVectorRequest{}
		for _, request := range want.Requests {
			request.Url = stripColdkeyQuery(request.Url)
			if !slices.Contains(wantRequests, request) {
				wantRequests = append(wantRequests, request)
			}
		}
		if !slices.Equal(got, wantRequests) {
			t.Fatalf("%s requests:\n%q\nwant:\n%q", name, got, wantRequests)
		}
		// Compare saved state structure without plaintext coldkey or authorization.
		var gotState, wantState snFleetDeviceState
		if err := json.Unmarshal([]byte(millis.ReplaceAllString(store.saved, `"signed_millis":0`)), &gotState); err != nil {
			t.Fatalf("%s got state unmarshal: %v", name, err)
		}
		if err := json.Unmarshal([]byte(want.State), &wantState); err != nil {
			t.Fatalf("%s want state unmarshal: %v", name, err)
		}
		if gotState.Coldkey != "" {
			t.Fatalf("%s saved plaintext coldkey", name)
		}
		if wantState.Coldkey != "" {
			wantKey, err := ParseColdkeyAddress(wantState.Coldkey)
			if err != nil {
				t.Fatalf("%s parse want coldkey: %v", name, err)
			}
			if gotState.ColdkeyHash == nil || !gotState.ColdkeyHash.Match(wantKey) {
				t.Fatalf("%s coldkey_hash does not match reference coldkey", name)
			}
			if strings.Contains(store.saved, wantState.Coldkey) {
				t.Fatalf("%s plaintext coldkey hex leaked into saved state", name)
			}
		} else if gotState.ColdkeyHash != nil {
			t.Fatalf("%s unexpected coldkey_hash after reset", name)
		}
		for _, s := range gotState.Signed {
			if s.Authorization != nil {
				t.Fatalf("%s retained plaintext authorization in signed binding", name)
			}
		}
		// Normalize salted hash and legacy fields to compare every remaining field byte-for-byte.
		gotState.ColdkeyHash = nil
		wantState.Coldkey = ""
		for _, s := range wantState.Signed {
			s.Authorization = nil
		}
		gotNorm, _ := json.Marshal(&gotState)
		wantNorm, _ := json.Marshal(&wantState)
		if string(gotNorm) != string(wantNorm) {
			t.Fatalf("%s state:\n%s\nwant:\n%s", name, gotNorm, wantNorm)
		}
	}
	check := func() error { _, err := device.CheckSync(ctx); return err }
	step("sign", vectors.Sign, check)
	if got := vectors.Sign.State; !regexp.MustCompile(vectors.BindingDigest).MatchString(got) {
		t.Fatalf("the signed state has no digest %s", vectors.BindingDigest)
	}
	step("resend", vectors.Resend, check)
	first := work
	lock.Lock()
	work = vectors.ReplayWork
	lock.Unlock()
	step("replay", vectors.Replay, check)
	lock.Lock()
	work = first
	lock.Unlock()
	step("leave", vectors.Leave, func() error { _, err := device.LeaveSync(ctx); return err })
	step("reset", vectors.Reset, device.Reset)
}
