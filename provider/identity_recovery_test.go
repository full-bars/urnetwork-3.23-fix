package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

func TestIdentityRecoveryVerdict(t *testing.T) {
	for _, tt := range []struct {
		msg     string
		limit   bool
		token   string
		missing bool
	}{
		{"Client does not exist.", false, "", true},
		{"Client does not exist.", true, "", false},
		{"Client does not exist.", false, "unexpected", false},
		{"401 Client does not exist.", false, "", false},
		{"Client does not exist", false, "", false},
		{"403", false, "", false},
	} {
		err := renewalRejection(&connect.AuthNetworkClientResult{ByClientJwt: tt.token, Error: &connect.AuthNetworkClientError{Message: tt.msg, ClientLimitExceeded: tt.limit}})
		if errors.Is(err, errClientMissing) != tt.missing {
			t.Fatal(tt)
		}
	}
}

func TestIdentityRecoveryBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget")
	now := time.Unix(1000, 0)
	reserve := func(key string, d time.Duration) bool { return updateRecoveryBudget(path, key, now.Add(d), 0) }
	if !reserve("a", 0) || reserve("b", 19*time.Minute) || !reserve("b", 22*time.Minute) || reserve("a", 23*time.Hour) {
		t.Fatal("network or slot cap")
	}
	hold := recoveryHold(&connect.HttpStatusError{StatusCode: 429, RetryAfter: 3 * time.Hour})
	if !updateRecoveryBudget(path, "", now.Add(time.Hour), hold) || reserve("c", 3*time.Hour) || !reserve("a", 24*time.Hour) {
		t.Fatal("retry-after")
	}
	if err := os.WriteFile(path, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if reserve("d", 48*time.Hour) {
		t.Fatal("corrupt budget allowed create")
	}
}

func TestIdentityRecovery(t *testing.T) {
	for _, mode := range []string{"running", "renewed", "expired", "returning", "direct-off", "wrong-network", "held", "canceled", "reload", "swap", "disabled", "account", "client", "limit", "stale", "invalid", "degraded", "lost", "disk"} {
		t.Run(mode, func(t *testing.T) {
			home := setTestHome(t)
			t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "1")
			t.Setenv("URNETWORK_HOT_RESTART", "1")
			t.Setenv("DISABLE_DIRECT_IP", "0")
			path := filepath.Join(home, ".urnetwork", "store")
			defer withGlobalStore(t, path)()
			now := time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)
			network := connect.NewId().String()
			id, next := connect.NewId(), connect.NewId()
			token := func(net, client string, exp time.Time) string {
				m := map[string]any{"network_id": net, "exp": exp.Unix()}
				if client != "" {
					m["client_id"] = client
				}
				return createFakeJWTWithClaims(m)
			}
			account := token(network, "", now.Add(time.Hour))
			if mode == "client" {
				account = token(network, next.String(), now.Add(time.Hour))
			}
			if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
				t.Fatal(err)
			}
			old := token(network, id.String(), now.Add(30*24*time.Hour))
			if mode == "wrong-network" {
				old = token(connect.NewId().String(), id.String(), now.Add(time.Hour))
			}
			if mode == "expired" {
				old = token(network, id.String(), time.Unix(1, 0))
			}
			key := "direct"
			if mode == "reload" || mode == "returning" {
				key = "fake-proxy"
			}
			entry := clientJWTEntry{ByClientJWT: old, NetworkID: network, ClientID: id.String(), MintedAt: now}
			if err := globalClientJWTStore.Put(key, entry); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "reload" || mode == "returning" {
				ctx = withProxyLaunchGen(ctx, beginProxyLaunch(key))
			}
			if mode == "disabled" {
				t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "0")
			}
			if mode == "swap" {
				identityHandoff.Lock()
				defer identityHandoff.Unlock()
			}
			degraded := renewalBackendDegraded
			renewalBackendDegraded = func() bool { return mode == "degraded" }
			defer func() { renewalBackendDegraded = degraded }()
			calls := 0
			replacement := token(network, next.String(), now.Add(time.Hour))
			r := identityRecovery{now: func() time.Time { return now }, held: func(time.Time) bool { return mode == "held" },
				admit: func(context.Context, int) (func(), error) {
					if mode == "account" {
						if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte("changed"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					return func() {}, nil
				},
				mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
					calls++
					switch mode {
					case "direct-off":
						t.Setenv("DISABLE_DIRECT_IP", "1")
					case "canceled":
						cancel()
					case "reload":
						beginProxyLaunch(key)
					case "limit":
						return &connect.AuthNetworkClientResult{Error: &connect.AuthNetworkClientError{ClientLimitExceeded: true}}, nil
					case "lost":
						return nil, context.DeadlineExceeded
					case "disk":
						rename := atomicFileRename
						t.Cleanup(func() { atomicFileRename = rename })
						atomicFileRename = func(src, dst string) error {
							if dst == path {
								return os.ErrPermission
							}
							return rename(src, dst)
						}
					case "invalid":
						return &connect.AuthNetworkClientResult{ByClientJwt: old}, nil
					case "stale":
						other := newClientJWTStore(path)
						entry.ByClientJWT = token(network, id.String(), now.Add(2*time.Hour))
						if err := other.Put(key, entry); err != nil {
							t.Fatal(err)
						}
					}
					return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
				}}
			cfg := proxyJWTWatcherConfig{IdentityKey: key, ClientID: id, CurrentJWT: old, recovery: &r, ProxyIndex: -1}
			if mode == "running" || mode == "renewed" || mode == "expired" || mode == "returning" {
				previous := renewClientJWTFn
				defer func() { renewClientJWTFn = previous }()
				renewals := 0
				renewClientJWTFn = func(_ context.Context, _, bearer string, requested connect.Id, _ string, _ *connect.ClientStrategy) (string, error) {
					renewals++
					if requested != id || bearer != account {
						t.Fatal("wrong renewal target")
					}
					if mode == "renewed" && renewals == 3 {
						cancel()
						return "", context.Canceled
					}
					if mode == "renewed" && renewals == 2 {
						return token(network, id.String(), now.Add(time.Hour)), nil
					}
					if mode == "returning" && renewals == 1 {
						return "", context.DeadlineExceeded
					}
					return "", errClientMissing
				}
				got, gotID, reused, err := provideAuth(ctx, nil, "", docopt.Opts{}, "test", key)
				if err != nil || !reused || got != old || gotID != id {
					t.Fatalf("startup %v %v", reused, err)
				}
				result := make(chan clientJWTEntry, 1)
				cfg.Replacement = result
				cfg.Refused = make(chan struct{}, 1)
				cfg.Refused <- struct{}{}
				cfg.OOB = connect.NewApiOutOfBandControl(ctx, nil, old, "")
				if mode == "renewed" {
					// Let the watcher finish publication before canceling it. The next
					// description lookup is only possible if it processes a new trigger.
					cfg.OnRenewed = func(jwt string) { entry.ByClientJWT = jwt; cfg.Refused <- struct{}{} }
				}
				cfg.after = func(d time.Duration) <-chan time.Time {
					if mode == "returning" && renewals == 1 {
						if d < 10*time.Minute {
							t.Fatal("no transient backoff")
						}
					} else if mode != "renewed" && (d < time.Minute || d >= 90*time.Second || calls != 0) {
						t.Fatalf("unexpected retry %v", d)
					}
					tick := make(chan time.Time, 1)
					tick <- now.Add(d)
					return tick
				}
				runProxyJWTWatcher(ctx, cfg)
				if mode == "renewed" {
					if calls != 0 || len(result) != 0 || renewals < 2 {
						t.Fatal("renewal did not win")
					}
				} else if len(result) != 1 || (<-result).ByClientJWT != replacement || calls != 1 || renewals < 2 {
					t.Fatal("missing replacement")
				}
				if mode != "renewed" {
					entry.ByClientJWT = replacement
				}
			} else {
				if result, reason := r.replace(ctx, cfg, account, old); result.ByClientJWT != "" {
					t.Fatalf("unexpected success %s", reason)
				}
				switch mode {
				case "held", "wrong-network", "account", "client", "disabled", "swap", "degraded":
					if calls != 0 {
						t.Fatal("unexpected create")
					}
				default:
					if calls != 1 {
						t.Fatal("did not reach create")
					}
				}
			}

			if got, _ := newClientJWTStore(path).Get(key); got.ByClientJWT != entry.ByClientJWT {
				t.Fatal("incorrect durable identity")
			}
			if got, _ := globalClientJWTStore.Get(key); mode != "stale" && got.ByClientJWT != entry.ByClientJWT {
				t.Fatal("incorrect memory identity")
			}
		})
	}
}

func TestIdentityRecoveryLiveSwitch(t *testing.T) {
	t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "")
	old := globalControlState
	globalControlState = newControlState()
	defer func() { globalControlState = old }()
	if !identityRecoveryEnabled() {
		t.Fatal("expected default on")
	}
	const key = "identity_self_heal"
	if validateControlValue(key, "maybe") == nil {
		t.Fatal("accepted invalid switch")
	}
	for _, v := range []string{"off", "on"} {
		if validateControlValue(key, v) != nil || globalControlState.set(key, v) != nil || identityRecoveryEnabled() != (v == "on") {
			t.Fatal(v)
		}
	}
	t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "0")
	if identityRecoveryEnabled() {
		t.Fatal("environment kill switch ignored")
	}
}
