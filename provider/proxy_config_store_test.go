package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

// Each of these decodes without an error, but reads as an empty list.
var emptiedProxyConfigs = []string{
	`null`,
	`{"serverz":{"192.0.2.7:1080:alice:canarypass":""}}`,
	`{"auths":null,"servers":{},"serverz":{"192.0.2.7:1080:alice:canarypass":""}}`,
	`{"servers":{"192.0.2.7:1080:alice:canarypass":""},"servers":null}`,
	`{"servers":{"192.0.2.7:1080:alice:canarypass":""},"Servers":{}}`,
	`{"auths":{"lab":{"user":"alice","password":"canarypass"}},"servers":{},"auths":null}`,
}

func TestEmptiedProxyConfigIsRefusedAndKept(t *testing.T) {
	for _, content := range emptiedProxyConfigs {
		t.Run(content, func(t *testing.T) {
			path := seedRawProxyConfig(t, content)
			for name, run := range map[string]func() error{
				"add":         func() error { return proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.1:1080", "-f")) },
				"remove":      func() error { return proxyRemove(mustParseArgs(t, "proxy", "remove", "192.0.2.1:1080")) },
				"remove all":  func() error { return proxyRemove(mustParseArgs(t, "proxy", "remove", "--all")) },
				"auth add":    func() error { return proxyAuthAdd(mustParseArgs(t, "proxy", "auth", "add", "k", "u", "p", "-f")) },
				"auth remove": func() error { return proxyAuthRemove(mustParseArgs(t, "proxy", "auth", "remove", "--all")) },
				"reload":      func() error { _, err := resolveDesiredProxySet("", nil); return err },
			} {
				err := run()
				if err == nil || !strings.Contains(err.Error(), "is damaged") {
					t.Fatalf("%s: err = %v, want a damaged config", name, err)
				}
				if strings.Contains(err.Error(), "canarypass") {
					t.Fatalf("%s: the error quotes a credential: %v", name, err)
				}
				requireBytes(t, path, content)
			}
			if _, trusted := udpPaidDesiredSet(&ProxyState{}); trusted {
				t.Fatal("the UDP sweep trusts the list")
			}
		})
	}
}

// Every shape a released version or a container script wrote, and the hand
// edits that lose nothing.
func TestExistingProxyConfigShapesLoad(t *testing.T) {
	for content, servers := range map[string]int{
		`{}`:                            0,
		`{"servers":{}}`:                0,
		`{"servers":null}`:              0,
		`{"auths":null,"servers":null}`: 0,
		`{"auths":{},"servers":{}}`:     0,
		`{"auths":{"":{"user":"","password":""}},"servers":null}`:                          0,
		`{"auths":null,"servers":{"192.0.2.7:1080":""}}`:                                   1,
		`{"servers":{"192.0.2.7:1080:u:p":""}}`:                                            1,
		`{"Auths":null,"Servers":{"192.0.2.7:1080":""}}`:                                   1,
		`{"auths":{"lab":{"user":"u","password":"p"}},"servers":{"192.0.2.7:1080":"lab"}}`: 1,
		"\n{\n  \"auths\": null,\n  \"servers\": {\"192.0.2.7:1080\": \"\"}\n}\n":          1,
		`{"auths":{"lab":null},"servers":{"192.0.2.7:1080":"lab","192.0.2.8:1080":""}}`:    2,
		`{"note":"home proxies","servers":{"192.0.2.7:1080":""}}`:                          1,
	} {
		seedRawProxyConfig(t, content)
		settings, err := loadProxySettings()
		if err != nil || len(settings) != servers {
			t.Errorf("%s: %d servers, err = %v, want %d", content, len(settings), err, servers)
		}
	}
}

// The proxies load, but a save would delete the field.
func TestUnknownProxyConfigFieldIsNotDropped(t *testing.T) {
	const content = `{"canaryfield":1,"servers":{"192.0.2.7:1080":""}}`
	path := seedRawProxyConfig(t, content)
	err := proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.1:1080"))
	if err == nil || !strings.Contains(err.Error(), "does not know") || strings.Contains(err.Error(), "canaryfield") {
		t.Fatalf("err = %v", err)
	}
	if err := proxyRemove(mustParseArgs(t, "proxy", "remove", "--match=192.0.2.7", "--yes")); err == nil {
		t.Fatal("remove --match dropped the field")
	}
	requireBytes(t, path, content)
}

// stubSpawnReloader is a reloader whose running proxies are given and whose
// launches are counted.
func stubSpawnReloader(t *testing.T, running ...*connect.ProxySettings) (reloader *ProxyReloader, cancelled func(key string) bool, spawned func() []string) {
	t.Helper()
	resetReloadTriggerForTest(t)
	t.Setenv("DISABLE_DIRECT_IP", "1")
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	stopped := map[string]bool{}
	var started []string
	reloader = &ProxyReloader{
		cancelMap:   map[string]context.CancelFunc{},
		cancelMapMu: &sync.Mutex{},
		runningAuth: map[string]*connect.ProxySettings{},
		state:       &ProxyState{Proxies: map[string]ProxyEntry{}},
		parentCtx:   ctx,
		wg:          &sync.WaitGroup{},
		spawnProxy: func(proxyCtx context.Context, settings *connect.ProxySettings, isNative bool, isURLSourced bool) {
			mu.Lock()
			started = append(started, settings.Key())
			mu.Unlock()
			<-proxyCtx.Done()
		},
		drainingProxies: map[string]context.CancelFunc{},
	}
	for i, settings := range running {
		key := settings.Key()
		reloader.cancelMap[key] = func() {
			mu.Lock()
			defer mu.Unlock()
			stopped[key] = true
		}
		reloader.runningAuth[key] = settings
		reloader.state.Proxies[key] = ProxyEntry{ID: i + 1, Source: "internal"}
	}
	if err := writeProxyState(reloader.state); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); reloader.wg.Wait() })
	return reloader, func(key string) bool {
			mu.Lock()
			defer mu.Unlock()
			return stopped[key]
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), started...)
		}
}

func proxyWithLogin(address, user, password string) *connect.ProxySettings {
	return &connect.ProxySettings{Network: "tcp", Address: address, Auth: &proxy.Auth{User: user, Password: password}}
}

func TestReloadKeepsThePoolOnAnEmptiedConfig(t *testing.T) {
	for _, content := range emptiedProxyConfigs {
		t.Run(content, func(t *testing.T) {
			path := seedRawProxyConfig(t, content)
			live := proxyWithLogin("192.0.2.7:1080", "alice", "canarypass")
			reloader, cancelled, _ := stubSpawnReloader(t, live)
			reloader.reload()
			if cancelled(live.Key()) || reloader.cancelMap[live.Key()] == nil {
				t.Fatal("the reload stopped a running proxy")
			}
			requireBytes(t, path, content)
		})
	}
}

// The auth key of a running proxy becomes null. Its login is only known to the
// running provider, so the proxy keeps running with it until the key is
// repaired, and the healthy proxies follow the list.
func TestReloadKeepsAProxyWhoseAuthKeyBecameNull(t *testing.T) {
	for _, entry := range []string{"192.0.2.7:1080", "192.0.2.7:1080:inline:other", "192.0.2.7:1080:alice:other"} {
		t.Run(entry, func(t *testing.T) {
			path := seedRawProxyConfig(t, `{"auths":{"lab":{"user":"alice","password":"pw"}},"servers":{"`+entry+`":"lab","192.0.2.8:1080:bob:pw":""}}`)
			live := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
			gone := proxyWithLogin("192.0.2.8:1080", "bob", "pw")
			reloader, cancelled, spawned := stubSpawnReloader(t, live, gone)
			reloader.reload()
			replaceRawProxyConfig(t, path, `{"auths":{"lab":null},"servers":{"`+entry+`":"lab"}}`)

			state, err := readProxyState()
			if err != nil {
				t.Fatal(err)
			}
			added, removed, err := planProxyRefreshFromState(state)
			if err != nil || len(added) != 0 || len(removed) != 1 || removed[0].key != gone.Key() {
				t.Fatalf("preview: added=%q removed=%v err=%v", added, removed, err)
			}
			if keys, err := currentDesiredProxyIdentities(); err != nil || !keys[live.Key()] {
				t.Fatalf("the running identity is not desired: %v %v", keys, err)
			}

			reloader.reload()
			if cancelled(live.Key()) || len(spawned()) != 0 {
				t.Fatalf("cancelled=%v spawned=%q, want the running proxy left alone", cancelled(live.Key()), spawned())
			}
			if !cancelled(gone.Key()) {
				t.Fatal("a proxy that left the list still runs")
			}
			if state, err := readProxyState(); err != nil || state.Proxies[live.Key()].ID != 1 {
				t.Fatalf("proxy.state lost the running proxy: %+v %v", state, err)
			}

			// the repair with the same login changes nothing for the worker
			if err := proxyAuthAdd(mustParseArgs(t, "proxy", "auth", "add", "lab", "alice", "pw", "-f")); err != nil {
				t.Fatal(err)
			}
			reloader.reload()
			if cancelled(live.Key()) || len(spawned()) != 0 {
				t.Fatal("the repair restarted the proxy")
			}
			// removing the server stops it
			if err := proxyRemove(mustParseArgs(t, "proxy", "remove", entry)); err != nil {
				t.Fatal(err)
			}
			reloader.reload()
			if !cancelled(live.Key()) {
				t.Fatal("the removed proxy still runs")
			}
		})
	}
}

func replaceRawProxyConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// Two accounts share one gateway address. Only the one whose own entry names the
// null key keeps running. The other one was removed, so it must stop.
func TestNullAuthKeyDoesNotKeepARemovedAccount(t *testing.T) {
	path := seedRawProxyConfig(t, `{"auths":{"lab":{"user":"alice","password":"pw"}},"servers":{"192.0.2.7:1080":"lab","192.0.2.7:1080:bob:pw":""}}`)
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
	bob := proxyWithLogin("192.0.2.7:1080", "bob", "pw")
	reloader, cancelled, spawned := stubSpawnReloader(t, alice, bob)
	reload := reloader.reload
	reload()
	if cancelled(alice.Key()) || cancelled(bob.Key()) || len(spawned()) != 0 {
		t.Fatal("the healthy list changed the pool")
	}

	replaceRawProxyConfig(t, path, `{"auths":{"lab":null},"servers":{"192.0.2.7:1080":"lab"}}`)
	state, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	added, removed, err := planProxyRefreshFromState(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 0 || len(removed) != 1 || removed[0].key != bob.Key() {
		t.Fatalf("preview: added=%q removed=%v", added, removed)
	}
	if keys, err := currentDesiredProxyIdentities(); err != nil || !keys[alice.Key()] || keys[bob.Key()] {
		t.Fatalf("desired identities = %v err = %v", keys, err)
	}
	for range 2 {
		reload()
		if cancelled(alice.Key()) || !cancelled(bob.Key()) || len(spawned()) != 0 {
			t.Fatalf("alice stopped=%v bob stopped=%v spawned=%q", cancelled(alice.Key()), cancelled(bob.Key()), spawned())
		}
	}
}

// The key moved from alice to bob before it became null, so alice was removed.
// The old record must not bring alice back, for example during a drain.
func TestRecordProxyAuthKeysForgetsAReplacedLogin(t *testing.T) {
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
	bob := proxyWithLogin("192.0.2.7:1080", "bob", "pw")
	state := &ProxyState{Proxies: map[string]ProxyEntry{alice.Key(): {AuthKeys: []string{"lab"}}, bob.Key(): {}}}
	servers := map[string]string{"192.0.2.7:1080": "lab"}
	_, authKeys := resolveInternalProxies(&ProxyConfig{Auths: map[string]*ProxyAuth{"lab": {User: "bob", Password: "pw"}}, Servers: servers}, nil)
	if !recordProxyAuthKeys(state, authKeys) {
		t.Fatal("no change recorded")
	}
	kept := keptLogins(state.Proxies, []*connect.ProxySettings{bob, alice})
	settings, _ := resolveInternalProxies(&ProxyConfig{Auths: map[string]*ProxyAuth{"lab": nil}, Servers: servers}, kept)
	if len(settings) != 1 || settings[0] != bob {
		t.Fatalf("kept %d proxies, want only bob", len(settings))
	}
}

// A start records the key names, so the first damaged reload can use them.
func TestStartupRecordsAuthKeys(t *testing.T) {
	seedRawProxyConfig(t, `{"auths":{"lab":{"user":"alice","password":"pw"}},"servers":{"192.0.2.7:1080":"lab","192.0.2.8:1080:bob:pw":"gone"}}`)
	state := &ProxyState{Proxies: map[string]ProxyEntry{}}
	settings, authKeys, err := loadInternalProxies(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := registerAndPersistStartupProxies(state, settings, map[string]string{}, authKeys); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, entry := range state.Proxies {
			connect.UnregisterProxy(entry.ID)
		}
	})
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw").Key()
	bob := proxyWithLogin("192.0.2.8:1080", "bob", "pw").Key()
	if len(state.Proxies) != 2 || !slices.Equal(state.Proxies[alice].AuthKeys, []string{"lab"}) || len(state.Proxies[bob].AuthKeys) != 0 {
		t.Fatalf("proxies = %+v", state.Proxies)
	}
}

// Two auth keys supply the login of one proxy. Either one can be removed while
// the other becomes null, and the proxy keeps running. Bob, removed from the
// same address, always stops.
func TestNullAuthKeyKeepsAProxyWithTwoKeys(t *testing.T) {
	const labEntry, workEntry = "192.0.2.7:1080", "192.0.2.7:1080:inline:other"
	for _, c := range []struct{ entry, left string }{{labEntry, "lab"}, {workEntry, "work"}} {
		t.Run(c.left, func(t *testing.T) {
			path := seedRawProxyConfig(t, `{"auths":{"lab":{"user":"alice","password":"pw"},"work":{"user":"alice","password":"pw"}},"servers":{"`+labEntry+`":"lab","`+workEntry+`":"work","192.0.2.7:1080:bob:pw":""}}`)
			alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
			bob := proxyWithLogin("192.0.2.7:1080", "bob", "pw")
			reloader, cancelled, spawned := stubSpawnReloader(t, alice, bob)
			reload := reloader.reload
			readState := func() *ProxyState {
				t.Helper()
				state, err := readProxyState()
				if err != nil {
					t.Fatal(err)
				}
				return state
			}
			reload()
			if names := readState().Proxies[alice.Key()].AuthKeys; !slices.Equal(names, []string{"lab", "work"}) {
				t.Fatalf("recorded keys = %q, want both", names)
			}
			if cancelled(alice.Key()) || cancelled(bob.Key()) || len(spawned()) != 0 {
				t.Fatal("the healthy list changed the pool")
			}

			replaceRawProxyConfig(t, path, `{"auths":{"`+c.left+`":null},"servers":{"`+c.entry+`":"`+c.left+`"}}`)
			added, removed, err := planProxyRefreshFromState(readState())
			if err != nil {
				t.Fatal(err)
			}
			if len(added) != 0 || len(removed) != 1 || removed[0].key != bob.Key() {
				t.Fatalf("preview: added=%q removed=%v", added, removed)
			}
			if keys, err := currentDesiredProxyIdentities(); err != nil || !keys[alice.Key()] || keys[bob.Key()] {
				t.Fatalf("desired identities = %v err = %v", keys, err)
			}
			for range 2 {
				reload()
				if cancelled(alice.Key()) || !cancelled(bob.Key()) || len(spawned()) != 0 {
					t.Fatalf("alice stopped=%v bob stopped=%v spawned=%q", cancelled(alice.Key()), cancelled(bob.Key()), spawned())
				}
				if names := readState().Proxies[alice.Key()].AuthKeys; !slices.Equal(names, []string{c.left}) {
					t.Fatalf("recorded keys = %q, want only %q", names, c.left)
				}
			}
		})
	}
}

func TestAuthKeysNameOnlyTheWinningLogin(t *testing.T) {
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
	bob := proxyWithLogin("192.0.2.7:1080", "bob", "pw")
	servers := map[string]string{"192.0.2.7:1080": "lab", "192.0.2.7:1080:inline:other": "work"}
	login := func(user, password string) *ProxyAuth { return &ProxyAuth{User: user, Password: password} }
	kept := map[serverAuthRef]*connect.ProxySettings{{"192.0.2.7:1080", "lab"}: alice}
	for _, c := range []struct {
		name       string
		auths      map[string]*ProxyAuth
		alice, bob []string
	}{
		{"one key is null, the other has the same login", map[string]*ProxyAuth{"lab": nil, "work": login("alice", "pw")}, []string{"lab", "work"}, nil},
		{"the kept login wins over another password", map[string]*ProxyAuth{"lab": nil, "work": login("alice", "new")}, []string{"lab"}, nil},
		{"a key moved to another account", map[string]*ProxyAuth{"lab": login("bob", "pw"), "work": login("alice", "pw")}, []string{"work"}, []string{"lab"}},
		{"a null key that supplied nothing", map[string]*ProxyAuth{"lab": login("alice", "pw"), "work": nil}, []string{"lab"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, authKeys := resolveInternalProxies(&ProxyConfig{Auths: c.auths, Servers: servers}, kept)
			if !slices.Equal(authKeys[alice.Key()], c.alice) || !slices.Equal(authKeys[bob.Key()], c.bob) {
				t.Fatalf("keys = %q", authKeys)
			}
		})
	}

	// Two passwords for one account: whichever wins, only its key is named.
	settings, authKeys := resolveInternalProxies(&ProxyConfig{Auths: map[string]*ProxyAuth{"lab": login("alice", "one"), "work": login("alice", "two")}, Servers: servers}, nil)
	want := map[string]string{"one": "lab", "two": "work"}[settings[len(settings)-1].Auth.Password]
	if !slices.Equal(authKeys[alice.Key()], []string{want}) {
		t.Fatalf("keys = %q, want only %q", authKeys, want)
	}
}

// A state file without key names loads, and a binary that does not know the
// field reads a new file.
func TestAuthKeysStateCompatibility(t *testing.T) {
	seedRawProxyConfig(t, `{"servers":{}}`)
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw").Key()
	type oldEntry struct {
		ID     int    `json:"id"`
		Health string `json:"health"`
		Source string `json:"source,omitempty"`
	}
	type oldState struct {
		Version int                 `json:"version,omitempty"`
		Proxies map[string]oldEntry `json:"proxies"`
	}
	old, err := json.Marshal(oldState{Version: proxyStateVersion, Proxies: map[string]oldEntry{alice: {ID: 7, Health: "up", Source: "internal"}}})
	if err != nil {
		t.Fatal(err)
	}
	path, err := proxyStatePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := readProxyState()
	if err != nil || state.Proxies[alice].ID != 7 || len(keptStateLogins(state.Proxies)) != 0 {
		t.Fatalf("state = %+v err = %v", state, err)
	}
	if !recordProxyAuthKeys(state, map[string][]string{alice: {"lab", "work"}}) || recordProxyAuthKeys(state, map[string][]string{alice: {"lab", "work"}}) {
		t.Fatal("the names must change the state once")
	}
	if err := writeProxyState(state); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var reread oldState
	if err := json.Unmarshal(b, &reread); err != nil || reread.Proxies[alice].ID != 7 {
		t.Fatalf("older reader: %+v err = %v", reread, err)
	}
	if state, err = readProxyState(); err != nil || !slices.Equal(state.Proxies[alice].AuthKeys, []string{"lab", "work"}) {
		t.Fatalf("state = %+v err = %v", state, err)
	}
}

// With no worker to keep, a null key falls back to the login in the entry.
func TestNullAuthKeyFallbackWithoutARunningProxy(t *testing.T) {
	seedRawProxyConfig(t, `{"auths":{"lab":null},"servers":{"192.0.2.7:1080:inline:pw":"lab"}}`)
	d, err := resolveDesiredProxySet("", nil)
	want := proxyWithLogin("192.0.2.7:1080", "inline", "pw")
	if err != nil || len(d.set) != 1 || !sameAuth(d.set[want.Key()], want) {
		t.Fatalf("set = %v err = %v", d, err)
	}
}

// typeAt runs a prompting command with stdin on a pipe, calls between once the
// prompt is printed, and then answers.
func typeAt(t *testing.T, prompt, answer string, command func() error, between func()) error {
	t.Helper()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = stdinR, stdoutW
	defer func() {
		os.Stdin, os.Stdout = stdin, stdout
		for _, f := range []*os.File{stdinR, stdinW, stdoutR} {
			f.Close()
		}
	}()

	prompted := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		var seen strings.Builder
		buf := make([]byte, 256)
		found := false
		for {
			n, err := stdoutR.Read(buf)
			seen.Write(buf[:n])
			if !found && strings.Contains(seen.String(), prompt) {
				found = true
				close(prompted)
			}
			if err != nil {
				return
			}
		}
	}()
	result := make(chan error, 1)
	go func() { result <- command() }()
	select {
	case <-prompted:
	case err := <-result:
		t.Fatalf("the command ended without the prompt: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no prompt")
	}
	between()
	if _, err := io.WriteString(stdinW, answer+"\n"); err != nil {
		t.Fatal(err)
	}
	err = <-result
	stdoutW.Close()
	<-drained
	return err
}

func TestAnsweringAPromptKeepsAConcurrentAdd(t *testing.T) {
	concurrentAdd := func(t *testing.T) func() {
		return func() {
			if err := proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.9:1080", "-f")); err != nil {
				t.Error(err)
			}
		}
	}
	const content = `{"auths":{"lab":{"user":"old","password":"old"}},"servers":{"192.0.2.7:1080":"lab"}}`

	t.Run("auth add", func(t *testing.T) {
		seedRawProxyConfig(t, content)
		err := typeAt(t, "Overwrite?", "y", func() error {
			return proxyAuthAdd(mustParseArgs(t, "proxy", "auth", "add", "lab", "alice", "pw"))
		}, concurrentAdd(t))
		cfg := readProxyConfig()
		if _, ok := cfg.Servers["192.0.2.9:1080"]; err != nil || !ok || cfg.Auths["lab"].User != "alice" {
			t.Fatalf("servers=%d login changed=%v err=%v", len(cfg.Servers), cfg.Auths["lab"].User == "alice", err)
		}
	})
	t.Run("add", func(t *testing.T) {
		seedRawProxyConfig(t, content)
		err := typeAt(t, "Change key?", "y", func() error {
			return proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.7:1080"))
		}, concurrentAdd(t))
		cfg := readProxyConfig()
		if _, ok := cfg.Servers["192.0.2.9:1080"]; err != nil || !ok || cfg.Servers["192.0.2.7:1080"] != "" {
			t.Fatalf("servers=%v err=%v", cfg.Servers, err)
		}
	})
	t.Run("a change that was not confirmed", func(t *testing.T) {
		seedRawProxyConfig(t, content)
		err := typeAt(t, "Change key?", "y", func() error {
			return proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.7:1080", "192.0.2.8:1080"))
		}, func() {
			if err := proxyAdd(mustParseArgs(t, "proxy", "add", "lab@192.0.2.8:1080", "-f")); err != nil {
				t.Error(err)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "at the same time") {
			t.Fatalf("err = %v", err)
		}
		if cfg := readProxyConfig(); cfg.Servers["192.0.2.7:1080"] != "lab" || cfg.Servers["192.0.2.8:1080"] != "lab" {
			t.Fatalf("servers = %v, want both unchanged", cfg.Servers)
		}
	})
}

// No command that edits the config may write while another one holds the lock.
func TestProxyConfigCommandsNeedTheProxyLock(t *testing.T) {
	const content = `{"auths":{"lab":{"user":"u","password":"p"}},"servers":{"192.0.2.7:1080":"lab"}}`
	path := seedRawProxyConfig(t, content)
	release, err := acquireProxyLock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, run := range []func() error{
		func() error { return proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.1:1080", "-f")) },
		func() error { return proxyRemove(mustParseArgs(t, "proxy", "remove", "192.0.2.7:1080")) },
		func() error { return proxyRemove(mustParseArgs(t, "proxy", "remove", "--all")) },
		func() error { return proxyAuthAdd(mustParseArgs(t, "proxy", "auth", "add", "k", "u", "p", "-f")) },
		func() error { return proxyAuthRemove(mustParseArgs(t, "proxy", "auth", "remove", "--all")) },
	} {
		if err := run(); !errors.Is(err, errProxyLockHeld) {
			t.Fatalf("err = %v, want the lock error", err)
		}
		requireBytes(t, path, content)
	}
}

const canarySource = "http://canaryuser:canarypass@127.0.0.1:1/token/canarypath/list?key=canarykey"

func requireNoCanary(t *testing.T, output string) {
	t.Helper()
	for _, secret := range []string{"canaryuser", "canarypass", "canarypath", "canarykey"} {
		if strings.Contains(output, secret) {
			t.Fatalf("the output holds a credential of the source URL:\n%s", output)
		}
	}
}

// The whole commands, with the fetch refused by a closed local port.
func TestSourceURLCredentialsAreNotPrinted(t *testing.T) {
	home := t.TempDir()
	for _, step := range []struct {
		want string
		args []string
	}{
		{"added source", []string{"proxy", "add", "192.0.2.1:1080", canarySource}},
		{"already added", []string{"proxy", "add", "--url=" + canarySource}},
		{"already added", []string{"proxy", "add-source", canarySource}},
		{"URL Sources", []string{"proxy", "summary"}},
		{"removed source", []string{"proxy", "remove-source", canarySource}},
		{"source not found", []string{"proxy", "remove-source", canarySource}},
	} {
		run := runProviderChild(t, home, step.args, time.Minute)
		if !run.exited || run.exitErr != nil || !strings.Contains(run.output, step.want) {
			t.Fatalf("%s: exited=%v err=%v, want %q", step.args[1], run.exited, run.exitErr, step.want)
		}
		requireNoCanary(t, run.output)
	}
	if got := sourceURLForDisplay("https://example.com/list.txt"); got != "https://example.com/list.txt" {
		t.Fatalf("a plain URL is shown as %q", got)
	}
}

// A file-backed add with a URL source took the proxy lock twice and failed.
func TestFileBackedAddStoresTheSourceAfterTheFile(t *testing.T) {
	home := t.TempDir()
	source := filepath.Join(home, "proxies.txt")
	if err := os.WriteFile(source, []byte("192.0.2.7:1080:u:p\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := writeProxyState(&ProxyState{Source: source, Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatal(err)
	}
	run := runProviderChild(t, home, []string{"proxy", "add", "192.0.2.8:1080:u:p", canarySource}, time.Minute)
	if !run.exited || run.exitErr != nil {
		t.Fatalf("exited=%v err=%v", run.exited, run.exitErr)
	}
	requireNoCanary(t, run.output)
	requireBytes(t, source, "192.0.2.7:1080:u:p\n192.0.2.8:1080:u:p\n")
	if state, err := readProxyURLState(); err != nil || len(state.Sources) != 1 {
		t.Fatalf("the source was not stored: %v", err)
	}
}

func TestFailedAddStoresNoSource(t *testing.T) {
	seedRawProxyConfig(t, `{"auths":null,"servers":{}}`)
	failSaves(t)
	if err := proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.1:1080", canarySource)); err == nil {
		t.Fatal("the add reported success")
	}
	if state, err := readProxyURLState(); err != nil || len(state.Sources) != 0 {
		t.Fatalf("a failed add stored a source: %v", err)
	}
}

// proxyStoreFailures break one read or one write of a reset.
var proxyStoreFailures = []struct {
	name, file string
	write      bool
}{
	{"state read", "proxy.state", false},
	{"state write", "proxy.state", true},
	{"url read", "proxy_url.json", false},
	{"url write", "proxy_url.json", true},
	{"config write", "proxy", true},
}

func failClearWrite(t *testing.T, file string) {
	t.Helper()
	state, urls := writeClearedProxyState, writeClearedProxyURLState
	t.Cleanup(func() { writeClearedProxyState, writeClearedProxyURLState = state, urls })
	if file == "proxy.state" {
		writeClearedProxyState = func(*ProxyState) error { return syscall.ENOSPC }
	} else {
		writeClearedProxyURLState = func(*ProxyURLState) error { return syscall.ENOSPC }
	}
}

func TestProxyRemoveAllReportsWhatWasNotCleared(t *testing.T) {
	for _, tc := range proxyStoreFailures {
		t.Run(tc.name, func(t *testing.T) {
			path := seedRawProxyConfig(t, `{"auths":null,"servers":{"192.0.2.7:1080":""}}`)
			if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{"192.0.2.7:1080": {ID: 1}}}); err != nil {
				t.Fatal(err)
			}
			if err := writeProxyURLState(&ProxyURLState{Sources: []string{canarySource}, Cache: map[string]ProxyURLEntry{"192.0.2.8:1080": {}}}); err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.write && tc.file == "proxy":
				failSaves(t)
			case tc.write:
				failClearWrite(t, tc.file)
			default:
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), tc.file), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			err := proxyRemove(docopt.Opts{"--all": true})
			if err == nil {
				t.Fatal("a partial reset reported success")
			}
			requireNoCanary(t, err.Error())
			servers := len(readProxyConfig().Servers)
			if tc.file == "proxy" {
				state, _ := readProxyState()
				if servers != 1 || len(state.Proxies) != 1 {
					t.Fatal("a failed first save changed another store")
				}
				return
			}
			if servers != 0 || !strings.Contains(err.Error(), tc.file+" not cleared") || !strings.Contains(err.Error(), "Cleared: the saved proxies, ") {
				t.Fatalf("servers=%d err=%v", servers, err)
			}
			if state, err := readProxyState(); tc.file != "proxy.state" && (err != nil || len(state.Proxies) != 0) {
				t.Fatalf("proxy.state was not cleared: %v", err)
			}
			if state, err := readProxyURLState(); tc.file != "proxy_url.json" && (err != nil || len(state.Cache)+len(state.Sources) != 0) {
				t.Fatalf("proxy_url.json was not cleared: %v", err)
			}
		})
	}
}
