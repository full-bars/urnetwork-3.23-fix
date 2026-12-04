//go:build linux || darwin

// `provider fleet storage` end to end: real descriptors, xattrs, journals and
// runtime owners, with only kernel mount facts synthetic. No chain, key or network.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/docopt/docopt-go"
	"golang.org/x/sys/unix"

	snchain "github.com/urfoundation/sn/chain"
	"github.com/urfoundation/sn/protocol"
	"github.com/urnetwork/connect/durablesys"
	"github.com/urnetwork/connect/durablevolume"
	"github.com/urnetwork/connect/internal/durablefixture"
	"github.com/urnetwork/connect/internal/durablepath"
)

// The test owns one private synthetic mount holding a new state directory.
type fleetStorageFixture struct {
	ctx     context.Context
	host    *durablefixture.Host
	volume  durablevolume.VolumeSpec
	state   string
	custody string
}

func newFleetStorageFixture(t *testing.T) *fleetStorageFixture {
	t.Helper()
	return newFleetStorageFixtureNamed(t, "state")
}

// A fixture whose state directory carries name, so a test can put a space in
// the paths every hint prints.
func newFleetStorageFixtureNamed(t *testing.T, name string) *fleetStorageFixture {
	t.Helper()
	parent := t.TempDir()
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	observed := filepath.Join(parent, "observed")
	if err := os.Mkdir(observed, 0700); err != nil {
		t.Fatal(err)
	}
	physical := durablefixture.New(t, t.Context(), observed)
	config, err := durablevolume.Load(physical.Reference)
	if err != nil {
		t.Fatal(err)
	}
	return fleetStorageFixtureOn(t, physical.Host, config.Volumes[0], filepath.Join(parent, name))
}

// fleetStorageSyntheticVolume builds a volume and host pair on a synthetic mount
// for a state directory of these tests. The provider's fleet fixture names the
// real mount when the host has one, so a second state directory cannot be built
// there; the storage tests need their own synthetic pair either way.
func fleetStorageSyntheticVolume(t *testing.T, stateRoot string) (*durablefixture.Fixture, durablevolume.VolumeSpec) {
	t.Helper()
	if err := os.MkdirAll(stateRoot, 0700); err != nil {
		t.Fatal(err)
	}
	physical := durablefixture.NewOwnerLocal(t, t.Context(), stateRoot)
	config, err := durablevolume.LoadOwnerLocal(physical.Reference)
	if err != nil {
		t.Fatal(err)
	}
	return physical, config.Volumes[0]
}

// A new state directory on an existing synthetic mount. Preparation is given
// only kernel facts: no declaration exists yet.
func fleetStorageFixtureOn(t *testing.T, host *durablefixture.Host, volume durablevolume.VolumeSpec, state string) *fleetStorageFixture {
	t.Helper()
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("URNETWORK_STATE_DIR", state)
	return &fleetStorageFixture{ctx: durablepath.WithHost(t.Context(), host), host: host, volume: volume, state: state, custody: filepath.Join(state, "fleet-custody")}
}

// The synthetic mount fixture, with every kernel fact injected.
func fleetStorageSyntheticFixture(t *testing.T) *fleetStorageFixture {
	t.Helper()
	durable, volume := fleetStorageSyntheticVolume(t, filepath.Join(t.TempDir(), "host-state"))
	return fleetStorageFixtureOn(t, durable.Host, volume, filepath.Join(volume.MountPath, "customer-state"))
}

// The same fixture on an approved real mount, with no host facts injected, so the
// pinned module's native journal opener reads what the mount holds. It skips
// where the host has no approved mount.
func fleetStorageRealFixture(t *testing.T) *fleetStorageFixture {
	t.Helper()
	real, ok := newFleetRealDurableFixture(t, t.Context(), filepath.Join(t.TempDir(), "anchor"))
	if !ok {
		t.Skip("no approved durable mount on this host")
	}
	config, err := durablevolume.LoadOwnerLocal(real.Reference)
	if err != nil {
		t.Fatal(err)
	}
	// The state directory sits beside the real root, on the mount the
	// declaration names; /tmp is its own filesystem, so it can't be there.
	state, err := os.MkdirTemp(filepath.Dir(real.Roots[0]), "storage-state-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	t.Setenv("URNETWORK_STATE_DIR", state)
	return &fleetStorageFixture{ctx: t.Context(), volume: config.Volumes[0], state: state, custody: filepath.Join(state, "fleet-custody")}
}

func (self *fleetStorageFixture) recoveryRoot() string {
	return filepath.Join(self.state, "fleet-mainnet-recovery")
}
func (self *fleetStorageFixture) nativeRoot() string {
	return filepath.Join(self.state, "fleet-native")
}

// Parses the real grammar, then runs the command. Options go through docopt, so
// a test can't call a form the usage doesn't have.
func (self *fleetStorageFixture) run(t *testing.T, args ...string) (durablevolume.Reference, string, error) {
	t.Helper()
	opts, err := parseArgsForTestErr(append([]string{"fleet", "storage"}, args...))
	if err != nil {
		t.Fatalf("%v does not parse: %v", args, err)
	}
	var stdout, stderr bytes.Buffer
	err = fleetStorage(self.ctx, opts, &stdout, &stderr)
	var reference durablevolume.Reference
	if err == nil {
		// Output is one JSON document and nothing else, so it can be saved.
		if decodeErr := json.Unmarshal(stdout.Bytes(), &reference); decodeErr != nil {
			t.Fatalf("%v stdout is not one JSON document: %v\n%s", args, decodeErr, stdout.String())
		}
	} else if stdout.Len() != 0 {
		t.Fatalf("refused %v still printed to stdout:\n%s", args, stdout.String())
	}
	return reference, stderr.String(), err
}

func (self *fleetStorageFixture) requestArgs() []string {
	return []string{"request", "--mount_path=" + self.volume.MountPath, "--filesystem_uuid=" + self.volume.FilesystemUuid, "--filesystem_type=" + self.volume.FilesystemType,
		"--former-writers-stopped", "--no-previous-owner-state", "--evidence=A new fleet: these keys have never signed a fleet write, and no other machine holds them."}
}

func (self *fleetStorageFixture) request(t *testing.T) durablevolume.Reference {
	t.Helper()
	reference, _, err := self.run(t, self.requestArgs()...)
	if err != nil {
		t.Fatal("valid request refused: ", err)
	}
	return reference
}

func (self *fleetStorageFixture) plan(t *testing.T, request durablevolume.Reference) durablevolume.Reference {
	t.Helper()
	reference, _, err := self.tryPlan(t, request)
	if err != nil {
		t.Fatal("valid plan refused: ", err)
	}
	return reference
}

func (self *fleetStorageFixture) tryPlan(t *testing.T, request durablevolume.Reference) (durablevolume.Reference, string, error) {
	t.Helper()
	return self.run(t, "plan", "--request="+request.Path, "--request-sha256="+request.Sha256)
}

func (self *fleetStorageFixture) tryApply(t *testing.T, plan durablevolume.Reference) (fleetStorageResult, string, error) {
	t.Helper()
	opts, err := parseArgsForTestErr([]string{"fleet", "storage", "apply", "--plan=" + plan.Path, "--plan-sha256=" + plan.Sha256})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err = fleetStorage(self.ctx, opts, &stdout, &stderr)
	var result fleetStorageResult
	if err == nil {
		if decodeErr := json.Unmarshal(stdout.Bytes(), &result); decodeErr != nil {
			t.Fatalf("apply stdout is not one JSON document: %v\n%s", decodeErr, stdout.String())
		}
	} else if stdout.Len() != 0 {
		t.Fatalf("refused apply still printed to stdout:\n%s", stdout.String())
	}
	return result, stderr.String(), err
}

// The whole customer path, returning the declaration a fleet write is given.
func (self *fleetStorageFixture) prepare(t *testing.T) durablevolume.Reference {
	t.Helper()
	result, _, err := self.tryApply(t, self.plan(t, self.request(t)))
	if err != nil {
		t.Fatal("valid apply refused: ", err)
	}
	return result.Declaration
}

// A fleet write's context: the declaration it was given, and these kernel facts
// when the fixture supplies them. A real mount needs none.
func (self *fleetStorageFixture) writeContext(declaration durablevolume.Reference) context.Context {
	ctx := durablevolume.WithReference(context.Background(), declaration)
	if self.host != nil {
		ctx = durablepath.WithHost(ctx, self.host)
	}
	return ctx
}

func fleetStorageRootAttributes(t *testing.T, root string) []string {
	t.Helper()
	file, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	buffer := make([]byte, 64*1024)
	count, err := durablesys.ListAttributes(int(file.Fd()), buffer)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, name := range strings.Split(string(buffer[:count]), "\x00") {
		if strings.HasPrefix(name, "user.urnetwork.") {
			names = append(names, name)
		}
	}
	return names
}

// Refusal left no custody: no generation or reservation on either journal
// directory, none of its members, and no marker, lease, control journal or
// declaration anywhere. A test's planted file is not what this looks for.
func (self *fleetStorageFixture) requireNothingEnrolled(t *testing.T) {
	t.Helper()
	self.requireNothingEnrolledExcept(t)
}

// The same, for a test that planted files itself: those paths are left to it.
func (self *fleetStorageFixture) requireNothingEnrolledExcept(t *testing.T, planted ...string) {
	t.Helper()
	skip := map[string]bool{}
	for _, path := range planted {
		skip[path] = true
	}
	for _, root := range []string{self.recoveryRoot(), self.nativeRoot()} {
		if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
			continue
		}
		for _, name := range fleetStorageRootAttributes(t, root) {
			if name == durablevolume.RootGenerationAttribute || name == durablevolume.PreparationAttribute {
				t.Fatalf("%s gained %s", root, name)
			}
		}
		for _, name := range []string{"initialized", "journal.json", "native-transactions.jsonl", "native-transactions"} {
			if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s/%s exists or can't be observed: %v", root, name, err)
			}
		}
	}
	for _, member := range []string{"recovery", "native"} {
		for _, name := range []string{"identity", "root.lease", "preparation.jsonl", "durable-volumes.json"} {
			path := filepath.Join(self.custody, member, name)
			if skip[path] {
				continue
			}
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s/%s exists or can't be observed: %v", member, name, err)
			}
		}
	}
	declaration := filepath.Join(self.custody, "durable-volumes.json")
	if skip[declaration] {
		return
	}
	if _, err := os.Lstat(declaration); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a combined declaration exists or can't be observed: %v", err)
	}
}

// The same, for a test that planted the combined declaration itself: no journal
// and no member custody was made, and the planted file is left to the test.
func (self *fleetStorageFixture) requireNothingEnrolledExceptDeclaration(t *testing.T) {
	t.Helper()
	self.requireNothingEnrolledExcept(t, filepath.Join(self.custody, "durable-volumes.json"))
}

func fleetStorageRefused(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("accepted; wanted a refusal naming %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("refused for another reason; wanted %q, got: %v", want, err)
	}
}

func fleetStorageRewrite(t *testing.T, path string, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return durablefixture.Digest(raw)
}

func fleetStorageDecode(t *testing.T, path string, target any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatal(err)
	}
}

// Rewrites one directory's request and re-pins it, as an operator editing the
// request files could, so the check under test is the one that has to refuse.
func (self *fleetStorageFixture) editRequest(t *testing.T, cover durablevolume.Reference, member string, edit func(*durablevolume.PreparationRequest)) durablevolume.Reference {
	t.Helper()
	var requests fleetStorageCover
	fleetStorageDecode(t, cover.Path, &requests)
	reference := &requests.Recovery
	if member == "native" {
		reference = &requests.Native
	}
	var request durablevolume.PreparationRequest
	fleetStorageDecode(t, reference.Path, &request)
	edit(&request)
	reference.Sha256 = fleetStorageRewrite(t, reference.Path, request)
	return durablevolume.Reference{Path: cover.Path, Sha256: fleetStorageRewrite(t, cover.Path, requests)}
}

// Rewrites the request one directory's plan embeds and re-pins the request file,
// the plan that carries it and both covers, as an edited input would arrive.
func (self *fleetStorageFixture) editPlanRequest(t *testing.T, plan durablevolume.Reference, member string, edit func(*durablevolume.PreparationRequest)) durablevolume.Reference {
	t.Helper()
	var plans fleetStorageCover
	fleetStorageDecode(t, plan.Path, &plans)
	planned := &plans.Recovery
	if member == "native" {
		planned = &plans.Native
	}
	var value durablevolume.PreparationPlan
	fleetStorageDecode(t, planned.Path, &value)
	var request durablevolume.PreparationRequest
	fleetStorageDecode(t, value.Request.Path, &request)
	edit(&request)
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(value.Request.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	digest := durablefixture.Digest(raw)
	value.RequestBytes, value.RequestSha256, value.Request.Sha256 = raw, digest, digest
	var requests fleetStorageCover
	fleetStorageDecode(t, plans.Request.Path, &requests)
	requested := &requests.Recovery
	if member == "native" {
		requested = &requests.Native
	}
	requested.Sha256 = digest
	plans.Request.Sha256 = fleetStorageRewrite(t, plans.Request.Path, requests)
	planned.Sha256 = fleetStorageRewrite(t, planned.Path, value)
	return durablevolume.Reference{Path: plan.Path, Sha256: fleetStorageRewrite(t, plan.Path, plans)}
}

// Rewrites one directory's former-writer fence and re-pins it all the way up.
func (self *fleetStorageFixture) editFence(t *testing.T, cover durablevolume.Reference, member string, edit func(*durablevolume.PreparationFence)) durablevolume.Reference {
	t.Helper()
	path := filepath.Join(self.custody, member, "former-writer.json")
	var fence durablevolume.PreparationFence
	fleetStorageDecode(t, path, &fence)
	edit(&fence)
	digest := fleetStorageRewrite(t, path, fence)
	return self.editRequest(t, cover, member, func(request *durablevolume.PreparationRequest) { request.FormerWriterFence.Sha256 = digest })
}

// The customer path yields one declaration, in the owner-local schema, under
// which the unchanged runtime owners open both journals. request and plan leave
// the journal directories exactly as they were.
func TestFleetStorageDeclarationOpensTheActualJournals(t *testing.T) {
	f := newFleetStorageFixture(t)
	request, hint, err := f.run(t, f.requestArgs()...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hint, "provider fleet storage plan --request="+fleetShellQuote(request.Path)+" --request-sha256="+request.Sha256) {
		t.Fatalf("request does not give the next command:\n%s", hint)
	}
	f.requireNothingEnrolled(t)
	plan, hint, err := f.tryPlan(t, request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hint, "provider fleet storage apply --plan="+fleetShellQuote(plan.Path)+" --plan-sha256="+plan.Sha256) {
		t.Fatalf("plan does not give the next command:\n%s", hint)
	}
	f.requireNothingEnrolled(t)
	result, hint, err := f.tryApply(t, plan)
	if err != nil {
		t.Fatal(err)
	}
	if result.Schema != fleetStorageResultSchema || result.Plan != plan || !reflect.DeepEqual(result.Roots, []string{f.recoveryRoot(), f.nativeRoot()}) {
		t.Fatalf("result: %+v", result)
	}
	for _, want := range []string{"--durable-volumes=" + fleetShellQuote(result.Declaration.Path), "--durable-volumes-sha256=" + result.Declaration.Sha256, "URNETWORK_STATE_DIR=" + fleetShellQuote(f.state)} {
		if !strings.Contains(hint, want) {
			t.Fatalf("apply does not say %q:\n%s", want, hint)
		}
	}
	config, err := durablevolume.LoadOwnerLocal(result.Declaration)
	if err != nil {
		t.Fatal("the declaration does not load as owner-local: ", err)
	}
	if len(config.Volumes) != 1 || len(config.Volumes[0].StateRoots) != 2 || config.Volumes[0].StateRoots[0].Path != f.recoveryRoot() || config.Volumes[0].StateRoots[1].Path != f.nativeRoot() {
		t.Fatalf("declaration: %+v", config)
	}
	// Lost output: the same plan returns the same declaration, and nothing new.
	again, _, err := f.tryApply(t, plan)
	if err != nil || !reflect.DeepEqual(again, result) {
		t.Fatalf("repeating the accepted plan changed its result: %+v %v", again, err)
	}
	ctx := f.writeContext(result.Declaration)
	store, err := openFleetRecoveryStore(ctx)
	if err != nil {
		t.Fatal("the actual recovery journal does not open: ", err)
	}
	if len(store.records) != 0 {
		t.Fatal("a fresh journal holds records")
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	// The pinned module's journal opener reads only a real mount: this module's
	// synthetic host facts are invisible to it. The handoff to that opener is
	// checked on a real mount by TestFleetStoragePreparedNativeJournalOpensWithThePinnedJournal.
	if f.host == nil {
		journal, err := snchain.OpenOwnerLocalJournal(ctx, f.nativeRoot())
		if err != nil {
			t.Fatal("the actual native journal does not open: ", err)
		}
		if err := journal.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// Runtime now owns the journal: the original plan can never reset it.
	if _, _, err := f.tryApply(t, plan); !errors.Is(err, durablevolume.ErrIdentity) {
		t.Fatalf("the original plan ran again over a live journal: %v", err)
	}
	if store, err = openFleetRecoveryStore(ctx); err != nil {
		t.Fatal("refusing the repeat disturbed the journal: ", err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
}

// A state directory with a space in its name keeps every printed command
// usable: the hints quote the paths they carry, and the quoted form is the one
// the next step is given.
func TestFleetStorageHintsQuotePathsWithSpaces(t *testing.T) {
	f := newFleetStorageFixtureNamed(t, "fleet state")
	state := f.state
	if fleetShellQuote(state) == state {
		t.Fatalf("the fixture path %s does not exercise quoting", state)
	}
	request, hint, err := f.run(t, f.requestArgs()...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hint, "provider fleet storage plan --request="+fleetShellQuote(request.Path)+" --request-sha256="+request.Sha256) {
		t.Fatalf("request does not give the quoted next command:\n%s", hint)
	}
	if strings.Contains(hint, "--request="+request.Path) {
		t.Fatalf("request gives the path unquoted, so the command would split:\n%s", hint)
	}
	plan, hint, err := f.tryPlan(t, request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hint, "provider fleet storage apply --plan="+fleetShellQuote(plan.Path)+" --plan-sha256="+plan.Sha256) {
		t.Fatalf("plan does not give the quoted next command:\n%s", hint)
	}
	if strings.Contains(hint, "--plan="+plan.Path) {
		t.Fatalf("plan gives the path unquoted, so the command would split:\n%s", hint)
	}
	result, hint, err := f.tryApply(t, plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--durable-volumes=" + fleetShellQuote(result.Declaration.Path), "--durable-volumes-sha256=" + result.Declaration.Sha256, "URNETWORK_STATE_DIR=" + fleetShellQuote(state)} {
		if !strings.Contains(hint, want) {
			t.Fatalf("apply does not say %q:\n%s", want, hint)
		}
	}
}

// All four mainnet writes run through their real journals on the declaration
// the customer path produced, against a local RPC with synthetic chain identity.
func TestFleetStorageDeclarationAdmitsEveryFleetWrite(t *testing.T) {
	for _, command := range []struct {
		name       string
		run        func(context.Context, docopt.Opts, *protocol.FleetManifest) error
		configure  func(*testing.T, *fleetMainnetTestFixture)
		sends      string
		wantNative bool
		// register opens the pinned module's native journal, whose custody reads
		// only a real mount that this module's synthetic host facts cannot stand
		// in for. Its case prepares on the approved mount when the host has one,
		// and skips otherwise.
		realMount bool
	}{
		{name: "register", run: fleetRegister, sends: "author_submitAndWatchExtrinsic", wantNative: true, realMount: true, configure: func(t *testing.T, fixture *fleetMainnetTestFixture) {
			fixture.opts["--substrate"] = []string{fixture.nativeWebsocket(t, true)}
			fixture.opts["--apply"] = true
		}},
		{name: "publish", run: fleetPublish, sends: "author_submitAndWatchExtrinsic", configure: func(t *testing.T, fixture *fleetMainnetTestFixture) {
			fixture.opts["--substrate"] = []string{fixture.nativeWebsocket(t, false)}
		}},
		{name: "bind", run: fleetBind, sends: "eth_sendRawTransaction", configure: func(t *testing.T, fixture *fleetMainnetTestFixture) { fixture.opts["--dry-run"] = false }},
		{name: "revoke", run: fleetRevoke, sends: "eth_sendRawTransaction", configure: func(t *testing.T, fixture *fleetMainnetTestFixture) { fixture.opts["--dry-run"] = false }},
	} {
		t.Run(command.name, func(t *testing.T) {
			fixture := newFleetMainnetTestFixture(t)
			command.configure(t, fixture)
			f := fleetStorageSyntheticFixture(t)
			if command.realMount {
				f = fleetStorageRealFixture(t)
			}
			declaration := f.prepare(t)
			if err := command.run(f.writeContext(declaration), fixture.opts, fixture.manifest); err != nil {
				t.Fatalf("%s refused the prepared declaration: %v", command.name, err)
			}
			if fixture.count(command.sends) != 1 {
				t.Fatalf("%s sent %d times", command.name, fixture.count(command.sends))
			}
			raw, err := os.ReadFile(filepath.Join(f.recoveryRoot(), "journal.json"))
			if err != nil {
				t.Fatal(err)
			}
			var journal fleetRecoveryJournal
			if err := json.Unmarshal(raw, &journal); err != nil || len(journal.Records) != 1 || journal.Records[0].Stage != "finalized" {
				t.Fatalf("%s left no finalized record in the prepared journal: %v\n%s", command.name, err, raw)
			}
			info, err := os.Stat(filepath.Join(f.nativeRoot(), "native-transactions.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if (0 < info.Size()) != command.wantNative {
				t.Fatalf("%s native journal holds %d bytes", command.name, info.Size())
			}
		})
	}
}

// Writes still refuse without the flags, or with anything but this exact
// declaration, once the storage is prepared. Nothing is sent in any of them.
func TestFleetStorageLeavesEveryWriteRefusalInPlace(t *testing.T) {
	for _, command := range []struct {
		name  string
		run   func(context.Context, docopt.Opts, *protocol.FleetManifest) error
		sends string
	}{
		{name: "register", run: fleetRegister, sends: "author_submitAndWatchExtrinsic"},
		{name: "publish", run: fleetPublish, sends: "author_submitAndWatchExtrinsic"},
		{name: "bind", run: fleetBind, sends: "eth_sendRawTransaction"},
		{name: "revoke", run: fleetRevoke, sends: "eth_sendRawTransaction"},
	} {
		t.Run(command.name, func(t *testing.T) {
			fixture := newFleetMainnetTestFixture(t)
			fixture.opts["--dry-run"] = false
			fixture.opts["--apply"] = true
			durable, volume := fleetStorageSyntheticVolume(t, filepath.Join(t.TempDir(), "host-state"))
			f := fleetStorageFixtureOn(t, durable.Host, volume, filepath.Join(volume.MountPath, "customer-state"))
			declaration := f.prepare(t)
			for _, refusal := range []struct {
				name string
				ctx  context.Context
				want string
			}{
				{"no flags", durablepath.WithHost(context.Background(), f.host), "explicit durable-volume declaration and hash are required"},
				{"another digest", f.writeContext(durablevolume.Reference{Path: declaration.Path, Sha256: fleetStorageTestDigest}), "declaration bytes differ"},
				{"the host's declaration, which names other roots", f.writeContext(durable.Reference), "outside the declared roots"},
			} {
				err := command.run(refusal.ctx, fixture.opts, fixture.manifest)
				fleetStorageRefused(t, err, refusal.want)
				if fixture.count(command.sends) != 0 {
					t.Fatalf("%s sent after refusing: %s", command.name, refusal.name)
				}
			}
			if _, err := os.Lstat(filepath.Join(f.recoveryRoot(), "journal.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a refused write opened the journal: %v", err)
			}
		})
	}
}

// One directory's own declaration is not enough for register, which is why the
// customer path publishes a single declaration naming both directories.
func TestFleetRegisterNeedsTheNativeJournalDeclared(t *testing.T) {
	fixture := newFleetMainnetTestFixture(t)
	durable, volume := fleetStorageSyntheticVolume(t, filepath.Join(t.TempDir(), "host-state"))
	f := fleetStorageFixtureOn(t, durable.Host, volume, filepath.Join(volume.MountPath, "customer-state"))
	f.prepare(t)
	path := filepath.Join(f.custody, "recovery", "durable-volumes.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fixture.opts["--substrate"] = []string{fixture.nativeWebsocket(t, true)}
	err = fleetRegister(f.writeContext(durablevolume.Reference{Path: path, Sha256: durablefixture.Digest(raw)}), fixture.opts, fixture.manifest)
	fleetStorageRefused(t, err, "outside the declared roots")
	if fixture.count("author_submitAndWatchExtrinsic") != 0 {
		t.Fatal("register sent without its native journal")
	}
}

// A prepared declaration names owner-local custody: daemon admission refuses it.
func TestFleetStorageDeclarationIsNotADaemonDeclaration(t *testing.T) {
	f := newFleetStorageFixture(t)
	declaration := f.prepare(t)
	if _, err := durablevolume.Load(declaration); err == nil {
		t.Fatal("the daemon loader accepted it")
	}
	if directory, err := durablepath.Open(f.writeContext(declaration), f.recoveryRoot(), durablevolume.ReadWrite, false); err == nil {
		directory.Close()
		t.Fatal("daemon admission opened a fleet journal")
	}
}

// What the operator must state can't be left out, and nothing is written first.
func TestFleetStorageRequestRefusals(t *testing.T) {
	statements := func(f *fleetStorageFixture, drop string) docopt.Opts {
		opts := docopt.Opts{"request": true, "--mount_path": f.volume.MountPath, "--filesystem_uuid": f.volume.FilesystemUuid, "--filesystem_type": f.volume.FilesystemType, "--former-writers-stopped": true, "--no-previous-owner-state": true, "--evidence": "checked"}
		delete(opts, drop)
		return opts
	}
	for _, test := range []struct {
		name string
		opts func(*fleetStorageFixture) docopt.Opts
		want string
	}{
		{"writers not stated stopped", func(f *fleetStorageFixture) docopt.Opts { return statements(f, "--former-writers-stopped") }, "--former-writers-stopped"},
		{"no previous state not stated", func(f *fleetStorageFixture) docopt.Opts { return statements(f, "--no-previous-owner-state") }, "--no-previous-owner-state"},
		{"no evidence", func(f *fleetStorageFixture) docopt.Opts { return statements(f, "--evidence") }, "--evidence"},
		{"blank evidence", func(f *fleetStorageFixture) docopt.Opts {
			opts := statements(f, "")
			opts["--evidence"] = "   "
			return opts
		}, "--evidence"},
		{"evidence past the fence's bound", func(f *fleetStorageFixture) docopt.Opts {
			opts := statements(f, "")
			opts["--evidence"] = strings.Repeat("x", 8193)
			return opts
		}, "--evidence"},
		{"relative mount", func(f *fleetStorageFixture) docopt.Opts {
			opts := statements(f, "")
			opts["--mount_path"] = "data"
			return opts
		}, "--mount_path"},
		{"state directory outside the mount", func(f *fleetStorageFixture) docopt.Opts {
			opts := statements(f, "")
			opts["--mount_path"] = f.state + "-sibling"
			return opts
		}, "URNETWORK_STATE_DIR"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			var stdout, stderr bytes.Buffer
			fleetStorageRefused(t, fleetStorage(f.ctx, test.opts(f), &stdout, &stderr), test.want)
			if _, err := os.Lstat(f.custody); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("custody files exist after refusal: %v", err)
			}
			f.requireNothingEnrolled(t)
		})
	}

	t.Run("missing state directory is not created", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		missing := f.state + "-missing"
		t.Setenv("URNETWORK_STATE_DIR", missing)
		_, _, err := f.run(t, f.requestArgs()...)
		fleetStorageRefused(t, err, "must already exist")
		if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("it was created: %v", err)
		}
	})
	for _, root := range []string{"fleet-mainnet-recovery", "fleet-native"} {
		t.Run("retained "+root, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			path := filepath.Join(f.state, root)
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "journal.json"), []byte("retained"), 0600); err != nil {
				t.Fatal(err)
			}
			_, _, err := f.run(t, f.requestArgs()...)
			fleetStorageRefused(t, err, "can't be prepared as new")
			if _, err := os.Lstat(f.custody); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("custody files exist after refusal: %v", err)
			}
		})
		t.Run("group-readable "+root+" keeps its mode", func(t *testing.T) {
			f := newFleetStorageFixture(t)
			path := filepath.Join(f.state, root)
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0750); err != nil {
				t.Fatal(err)
			}
			_, _, err := f.run(t, f.requestArgs()...)
			fleetStorageRefused(t, err, "private directory")
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0750 {
				t.Fatalf("mode changed: %v %v", info, err)
			}
		})
		t.Run("symlinked "+root, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			target := f.state + "-elsewhere"
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(f.state, root)); err != nil {
				t.Fatal(err)
			}
			_, _, err := f.run(t, f.requestArgs()...)
			fleetStorageRefused(t, err, "private directory")
		})
	}
	t.Run("a second request never replaces the first", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		first := f.request(t)
		before, err := os.ReadFile(first.Path)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = f.run(t, f.requestArgs()...)
		fleetStorageRefused(t, err, "--request-sha256="+first.Sha256)
		after, err := os.ReadFile(first.Path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("the request changed: %v", err)
		}
	})
	t.Run("an interrupted request resumes only on the same statements", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		first := f.request(t)
		if err := os.Remove(first.Path); err != nil {
			t.Fatal(err)
		}
		again := f.request(t)
		if again != first {
			t.Fatalf("the same statements gave another request: %+v %+v", first, again)
		}
		if err := os.Remove(first.Path); err != nil {
			t.Fatal(err)
		}
		args := f.requestArgs()
		args[len(args)-1] = "--evidence=something else"
		_, _, err := f.run(t, args...)
		fleetStorageRefused(t, err, "already exists with other contents")
	})
}

// Everything the owner-custody preparation dispatcher's plan refuses, refused the same
// way here, on both directories, with no custody created.
func TestFleetStoragePlanRefusals(t *testing.T) {
	type edit func(*testing.T, *fleetStorageFixture, durablevolume.Reference, string) durablevolume.Reference
	request := func(change func(*fleetStorageFixture, *durablevolume.PreparationRequest)) edit {
		return func(t *testing.T, f *fleetStorageFixture, cover durablevolume.Reference, member string) durablevolume.Reference {
			return f.editRequest(t, cover, member, func(value *durablevolume.PreparationRequest) { change(f, value) })
		}
	}
	fence := func(change func(*durablevolume.PreparationFence)) edit {
		return func(t *testing.T, f *fleetStorageFixture, cover durablevolume.Reference, member string) durablevolume.Reference {
			return f.editFence(t, cover, member, change)
		}
	}
	state := func(change func(*testing.T, *fleetStorageFixture, string)) edit {
		return func(t *testing.T, f *fleetStorageFixture, cover durablevolume.Reference, member string) durablevolume.Reference {
			change(t, f, member)
			return cover
		}
	}
	rootOf := func(f *fleetStorageFixture, member string) string {
		if member == "native" {
			return f.nativeRoot()
		}
		return f.recoveryRoot()
	}
	inputs := func(change func(map[string]any)) func(*fleetStorageFixture, *durablevolume.PreparationRequest) {
		return func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			var fields map[string]any
			if err := json.Unmarshal(value.Owners[0].Inputs, &fields); err != nil {
				panic(err)
			}
			change(fields)
			raw, err := json.Marshal(fields)
			if err != nil {
				panic(err)
			}
			value.Owners[0].Inputs = raw
		}
	}
	for _, test := range []struct {
		name string
		edit edit
		want string
	}{
		{"daemon scope", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) { value.Scope = "daemon" }), "explicit scope"},
		{"restore purpose has no adapter here", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.Purpose, value.Owners[0].Purpose = "restore", "restore"
		}), "restore checkpoint adapters are required"},
		{"another root", request(func(f *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.RootPath = filepath.Join(f.state, "elsewhere")
		}), "fleet writes here open"},
		{"another owner kind", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.Owners[0].Kind = "mainnet-owner-signing"
		}), "as its one owner"},
		{"a second owner", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.Owners = append(value.Owners, value.Owners[0])
		}), "as its one owner"},
		{"a retained owner purpose", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.Owners[0].Purpose = "retained"
		}), "fixed fresh kind"},
		{"an owner below the root", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.Owners[0].RelativePath = "below"
		}), "fixed fresh kind"},
		{"a private key in the inputs", request(inputs(func(fields map[string]any) { fields["private_key"] = "forbidden" })), "unknown field"},
		{"another mount", request(func(f *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.MountPath = f.state
		}), "absent, ambiguous or has another filesystem type"},
		{"another filesystem type", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) { value.FilesystemType = "xfs" }), "absent, ambiguous or has another filesystem type"},
		{"an uppercase uuid", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.FilesystemUuid = "ABCD-1234"
		}), "uuid is not canonical"},
		{"no reserve", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) { value.MinAvailableBytes = 0 }), "below the fleet floors"},
		{"no inode reserve", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) { value.MinAvailableInodes = 0 }), "below the fleet floors"},
		{"a lowered byte reserve", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.MinAvailableBytes = 1
		}), "below the fleet floors"},
		{"a lowered inode reserve", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.MinAvailableInodes = 1
		}), "below the fleet floors"},
		{"no limits", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.Limits = durablevolume.PreparationLimits{}
		}), "capacities are absent"},
		{"a marker inside the journal directory", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.MarkerPath = filepath.Join(value.RootPath, "identity")
		}), "the request command writes"},
		{"staging inside the journal directory", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.StagingDirectory = filepath.Join(value.RootPath, "staging")
		}), "the request command writes"},
		{"a marker outside the mount", request(func(_ *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.MarkerPath = "/outside/identity"
		}), "the request command writes"},
		{"writers not stopped", fence(func(value *durablevolume.PreparationFence) { value.FormerWritersStopped = false }), "stopped former-writer evidence"},
		{"previous state", fence(func(value *durablevolume.PreparationFence) { value.NoPreviousOwnerState = false }), "stopped former-writer evidence"},
		{"blank evidence", fence(func(value *durablevolume.PreparationFence) { value.Evidence = " " }), "stopped former-writer evidence"},
		{"evidence past its bound", fence(func(value *durablevolume.PreparationFence) { value.Evidence = strings.Repeat("x", 8193) }), "stopped former-writer evidence"},
		{"a fence for another inode", fence(func(value *durablevolume.PreparationFence) { value.RootInode++ }), "stopped former-writer evidence"},
		{"a fence for another root", fence(func(value *durablevolume.PreparationFence) { value.RootPath += "-other" }), "stopped former-writer evidence"},
		{"fence bytes changed after the pin", func(t *testing.T, f *fleetStorageFixture, cover durablevolume.Reference, member string) durablevolume.Reference {
			var value durablevolume.PreparationFence
			path := filepath.Join(f.custody, member, "former-writer.json")
			fleetStorageDecode(t, path, &value)
			value.Evidence = "changed afterwards"
			fleetStorageRewrite(t, path, value)
			return cover
		}, "former-writer fence bytes differ"},
		{"request bytes changed after the pin", func(t *testing.T, f *fleetStorageFixture, cover durablevolume.Reference, member string) durablevolume.Reference {
			var value durablevolume.PreparationRequest
			path := filepath.Join(f.custody, member, "preparation-request.json")
			fleetStorageDecode(t, path, &value)
			value.Limits.MaxEntries++
			fleetStorageRewrite(t, path, value)
			return cover
		}, "bytes differ from the accepted sha256: digest"},
		{"a file in the journal directory", state(func(t *testing.T, f *fleetStorageFixture, member string) {
			if err := os.WriteFile(filepath.Join(rootOf(f, member), "retained"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}), "existing custody cannot be reenrolled"},
		{"custody metadata on the journal directory", state(func(t *testing.T, f *fleetStorageFixture, member string) {
			file, err := os.Open(rootOf(f, member))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if err := durablesys.SetAttribute(int(file.Fd()), "user.urnetwork.previous", []byte("x"), durablesys.AttributeCreate); err != nil {
				t.Fatal(err)
			}
		}), "previous owner custody metadata"},
		{"a group-readable journal directory", state(func(t *testing.T, f *fleetStorageFixture, member string) {
			if err := os.Chmod(rootOf(f, member), 0750); err != nil {
				t.Fatal(err)
			}
		}), "private and owned"},
		{"a replaced journal directory", state(func(t *testing.T, f *fleetStorageFixture, member string) {
			root := rootOf(f, member)
			if err := os.Rename(root, root+".original"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
		}), "stopped former-writer evidence"},
		{"group-readable custody files", state(func(t *testing.T, f *fleetStorageFixture, member string) {
			if err := os.Chmod(filepath.Join(f.custody, member), 0750); err != nil {
				t.Fatal(err)
			}
		}), "private and owned"},
		{"a read-only filesystem", state(func(_ *testing.T, f *fleetStorageFixture, _ string) { f.host.SetReadOnly(true) }), "write reserve is unavailable"},
		{"below the byte reserve", state(func(_ *testing.T, f *fleetStorageFixture, _ string) {
			f.host.SetReserve(fleetStorageMinAvailableBytes-1, fleetStorageMinAvailableInodes)
		}), "write reserve is unavailable"},
		{"below the inode reserve", state(func(_ *testing.T, f *fleetStorageFixture, _ string) {
			f.host.SetReserve(fleetStorageMinAvailableBytes, fleetStorageMinAvailableInodes-1)
		}), "write reserve is unavailable"},
	} {
		// The native member comes second, so a refusal there has already
		// planned recovery, and still enrolls nothing anywhere.
		for _, member := range []string{"recovery", "native"} {
			t.Run(test.name+"/"+member, func(t *testing.T) {
				f := newFleetStorageFixture(t)
				cover := test.edit(t, f, f.request(t), member)
				_, _, err := f.tryPlan(t, cover)
				fleetStorageRefused(t, err, test.want)
				f.requireNothingEnrolled(t)
				if _, err := os.Lstat(filepath.Join(f.custody, "preparation-plan.json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a refused plan left its cover: %v", err)
				}
			})
		}
	}
	// Any retained metadata means earlier custody: it is refused and left alone.
	for _, member := range []string{"recovery", "native"} {
		for _, name := range []string{"identity", "root.lease", "preparation.jsonl", "durable-volumes.json"} {
			t.Run("a retained "+name+"/"+member, func(t *testing.T) {
				f := newFleetStorageFixture(t)
				cover := f.request(t)
				path := filepath.Join(f.custody, member, name)
				if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
				_, _, err := f.tryPlan(t, cover)
				fleetStorageRefused(t, err, "already exists without this plan's custody")
				raw, err := os.ReadFile(path)
				if err != nil || string(raw) != "old" {
					t.Fatalf("it was changed: %q %v", raw, err)
				}
			})
		}
	}
	// Capacities are per format, so each is exercised on its own directory.
	for _, test := range []struct {
		name, member, field string
		value               any
		want                string
	}{
		{"a larger recovery journal", "recovery", "maximum_bytes", fleetRecoveryMaxBytes + 1, "differ from its fixed runtime profile"},
		{"more recovery records", "recovery", "maximum_records", fleetRecoveryMaxRecords + 1, "differ from its fixed runtime profile"},
		{"a larger raw record", "recovery", "maximum_raw_record_bytes", fleetRecoveryMaxRaw + 1, "differ from its fixed runtime profile"},
		{"a renamed recovery journal", "recovery", "name", "../journal.json", "differ from its fixed runtime profile"},
		{"a larger native journal", "native", "maximum_journal_bytes", 16*1024*1024 + 1, "fixed runtime profile"},
		{"more native raw bytes", "native", "maximum_raw_bytes", 64*1024*1024 + 1, "fixed runtime profile"},
		{"more native raw members", "native", "maximum_raw_members", 10001, "fixed runtime profile"},
		{"a larger native record", "native", "maximum_raw_record_bytes", 1024*1024 + 1, "fixed runtime profile"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			cover := f.editRequest(t, f.request(t), test.member, func(value *durablevolume.PreparationRequest) {
				inputs(func(fields map[string]any) { fields[test.field] = test.value })(f, value)
			})
			_, _, err := f.tryPlan(t, cover)
			fleetStorageRefused(t, err, test.want)
			f.requireNothingEnrolled(t)
		})
	}
	// The shared adapter's own refusal for anything outside its registry, below
	// this command's check that a directory has its one owner.
	t.Run("the adapter refuses every other kind", func(t *testing.T) {
		for _, kind := range []string{"provider-claim-queue", "mainnet-owner-signing", "validator-attempt-ledger", "unknown"} {
			f := newFleetStorageFixture(t)
			cover := f.editRequest(t, f.request(t), "recovery", func(value *durablevolume.PreparationRequest) { value.Owners[0].Kind = kind })
			var requests fleetStorageCover
			fleetStorageDecode(t, cover.Path, &requests)
			if _, err := durablepath.PlanOwnerLocalPreparation(f.ctx, requests.Recovery, fleetStorageAdapter()); err == nil {
				t.Fatalf("%s was planned", kind)
			}
		}
	})
	for _, test := range []struct {
		name string
		args func(durablevolume.Reference) []string
		want string
	}{
		{"another digest", func(cover durablevolume.Reference) []string {
			return []string{"plan", "--request=" + cover.Path, "--request-sha256=" + fleetStorageTestDigest}
		}, "bytes differ from the accepted sha256: digest"},
		{"a bare digest", func(cover durablevolume.Reference) []string {
			return []string{"plan", "--request=" + cover.Path, "--request-sha256=" + strings.TrimPrefix(cover.Sha256, "sha256:")}
		}, "bytes differ from the accepted sha256: digest"},
		{"a relative path", func(cover durablevolume.Reference) []string {
			return []string{"plan", "--request=preparation-request.json", "--request-sha256=" + cover.Sha256}
		}, "absolute path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			_, _, err := f.run(t, test.args(f.request(t))...)
			fleetStorageRefused(t, err, test.want)
			f.requireNothingEnrolled(t)
		})
	}
	t.Run("one directory's request is not a cover", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		var requests fleetStorageCover
		fleetStorageDecode(t, f.request(t).Path, &requests)
		_, _, err := f.tryPlan(t, requests.Recovery)
		if err == nil {
			t.Fatal("a member request planned as a cover")
		}
		f.requireNothingEnrolled(t)
	})
	t.Run("another state directory", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		cover := f.request(t)
		t.Setenv("URNETWORK_STATE_DIR", f.state+"-other")
		_, _, err := f.tryPlan(t, cover)
		fleetStorageRefused(t, err, "URNETWORK_STATE_DIR")
		f.requireNothingEnrolled(t)
	})
	t.Run("a repeated plan returns the retained one", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		cover := f.request(t)
		first := f.plan(t, cover)
		second := f.plan(t, cover)
		if first != second {
			t.Fatalf("the plan changed: %+v %+v", first, second)
		}
		entries, err := os.ReadDir(filepath.Join(f.custody, "recovery", "staging"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("a repeated plan staged again: %v %v", entries, err)
		}
	})
	t.Run("a retained plan is not reused for another request", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		cover := f.request(t)
		f.plan(t, cover)
		other := f.editRequest(t, cover, "recovery", func(value *durablevolume.PreparationRequest) { value.MinAvailableInodes++ })
		_, _, err := f.tryPlan(t, other)
		fleetStorageRefused(t, err, "planned from another request")
	})
	t.Run("a retained plan the apply path would refuse", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		cover := f.request(t)
		f.plan(t, cover)
		var plans fleetStorageCover
		fleetStorageDecode(t, filepath.Join(f.custody, fleetStoragePlanFile), &plans)
		var retained durablevolume.PreparationPlan
		fleetStorageDecode(t, plans.Native.Path, &retained)
		// The request reference still matches, and the bytes apply authenticates
		// are gone: a digest for this plan would be a pin apply refuses.
		retained.RequestBytes = nil
		fleetStorageRewrite(t, plans.Native.Path, retained)
		_, _, err := f.tryPlan(t, cover)
		fleetStorageRefused(t, err, "does not carry the accepted request")
		f.requireNothingEnrolled(t)
	})
}

// Everything the owner-custody preparation dispatcher's apply refuses, before any effect.
func TestFleetStorageApplyRefusals(t *testing.T) {
	editMember := func(t *testing.T, plan durablevolume.Reference, member string, change func(*durablevolume.PreparationPlan)) durablevolume.Reference {
		var plans fleetStorageCover
		fleetStorageDecode(t, plan.Path, &plans)
		reference := &plans.Recovery
		if member == "native" {
			reference = &plans.Native
		}
		var value durablevolume.PreparationPlan
		fleetStorageDecode(t, reference.Path, &value)
		change(&value)
		reference.Sha256 = fleetStorageRewrite(t, reference.Path, value)
		return durablevolume.Reference{Path: plan.Path, Sha256: fleetStorageRewrite(t, plan.Path, plans)}
	}
	for _, test := range []struct {
		name string
		edit func(*testing.T, *fleetStorageFixture, durablevolume.Reference) durablevolume.Reference
		want string
	}{
		{"another digest", func(_ *testing.T, _ *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			return durablevolume.Reference{Path: plan.Path, Sha256: fleetStorageTestDigest}
		}, "bytes differ from the accepted sha256: digest"},
		{"a relative path", func(_ *testing.T, _ *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			return durablevolume.Reference{Path: "preparation-plan.json", Sha256: plan.Sha256}
		}, "absolute path"},
		{"a member plan changed after the pin", func(t *testing.T, _ *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			var plans fleetStorageCover
			fleetStorageDecode(t, plan.Path, &plans)
			var value durablevolume.PreparationPlan
			fleetStorageDecode(t, plans.Recovery.Path, &value)
			value.Nonce[0] ^= 1
			fleetStorageRewrite(t, plans.Recovery.Path, value)
			return plan
		}, "bytes differ from the accepted sha256: digest"},
		{"a plan that grants restart", func(t *testing.T, _ *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			return editMember(t, plan, "recovery", func(value *durablevolume.PreparationPlan) { value.RestartAuthorized = true })
		}, "is not a fresh preparation plan"},
		{"a plan for another owner's census", func(t *testing.T, _ *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			return editMember(t, plan, "recovery", func(value *durablevolume.PreparationPlan) { value.Owners[0].Owner.Kind = "provider-claim-queue" })
		}, "plans an owner scope the request does not name"},
		{"a fence changed after the plan", func(t *testing.T, f *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			path := filepath.Join(f.custody, "recovery", "former-writer.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			return plan
		}, "former-writer fence for"},
		{"a file in the journal directory", func(t *testing.T, f *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			if err := os.WriteFile(filepath.Join(f.recoveryRoot(), "retained"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			return plan
		}, "not empty"},
		{"a replaced journal directory", func(t *testing.T, f *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			root := f.recoveryRoot()
			if err := os.Rename(root, root+".original"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			return plan
		}, "changed since it was planned"},
		{"a remounted filesystem", func(_ *testing.T, f *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			f.host.ReplaceMount()
			return plan
		}, "physical generation changed"},
		{"a read-only filesystem", func(_ *testing.T, f *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			f.host.SetReadOnly(true)
			return plan
		}, "write reserve is unavailable"},
		{"below the reserve", func(_ *testing.T, f *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
			f.host.SetReserve(1, 1)
			return plan
		}, "write reserve is unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			plan := test.edit(t, f, f.plan(t, f.request(t)))
			_, _, err := f.tryApply(t, plan)
			fleetStorageRefused(t, err, test.want)
			if _, err := os.Lstat(filepath.Join(f.custody, "durable-volumes.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a refused apply published a declaration: %v", err)
			}
		})
	}
	// A census that no longer matches the staged files is refused by the apply
	// path on its own: the plan is authentic, but a source identity differs from
	// the one that was bound at planning time. That refusal has to come before
	// either journal is prepared.
	t.Run("a plan with a source it did not stage", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := editMember(t, f.plan(t, f.request(t)), "native", func(value *durablevolume.PreparationPlan) {
			value.Sources[0].Identity.Inode++
		})
		_, _, err := f.tryApply(t, plan)
		fleetStorageRefused(t, err, "differs from the accepted plan")
		f.requireNothingEnrolled(t)
	})
	// The native member comes second, so a plan refused there has already been
	// read past the recovery member. Neither root may be enrolled.
	t.Run("a later member plan changed after the pin", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := f.plan(t, f.request(t))
		var plans fleetStorageCover
		fleetStorageDecode(t, plan.Path, &plans)
		var value durablevolume.PreparationPlan
		fleetStorageDecode(t, plans.Native.Path, &value)
		value.Nonce[0] ^= 1
		fleetStorageRewrite(t, plans.Native.Path, value)
		_, _, err := f.tryApply(t, plan)
		fleetStorageRefused(t, err, "bytes differ from the accepted sha256: digest")
		f.requireNothingEnrolled(t)
	})
	// A census that names one source twice is refused by the apply path on its
	// own, and that refusal must come before either journal is prepared.
	t.Run("a later member plan that names a source twice", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := editMember(t, f.plan(t, f.request(t)), "native", func(value *durablevolume.PreparationPlan) {
			value.Sources = append(value.Sources, value.Sources[0])
		})
		_, _, err := f.tryApply(t, plan)
		fleetStorageRefused(t, err, "source paths are duplicated")
		f.requireNothingEnrolled(t)
	})
	// A request that a later plan embeds with no reserve at all is the same
	// class: the declaration loader refuses it inside the member apply, so the
	// preflight has to refuse it before the first journal is prepared.
	t.Run("a later member request with no reserve", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := f.editPlanRequest(t, f.plan(t, f.request(t)), "native", func(value *durablevolume.PreparationRequest) {
			value.MinAvailableBytes = 0
		})
		_, _, err := f.tryApply(t, plan)
		fleetStorageRefused(t, err, "below the fleet floors")
		f.requireNothingEnrolled(t)
	})
	// The declaration the plan's request names is validated by the member apply
	// as well. A filesystem type it refuses is an input, so it must be refused
	// before the first journal is prepared.
	t.Run("a later member request naming an unsupported filesystem", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := f.editPlanRequest(t, f.plan(t, f.request(t)), "native", func(value *durablevolume.PreparationRequest) {
			value.FilesystemType = "apfs"
		})
		_, _, err := f.tryApply(t, plan)
		fleetStorageRefused(t, err, "filesystem type is unsupported")
		f.requireNothingEnrolled(t)
	})
	// A request replaced after it was planned is the same class of refusal: it
	// is an input, so it must be caught before the first journal is prepared.
	t.Run("a later member request changed after the plan", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := f.plan(t, f.request(t))
		path := filepath.Join(f.custody, "native", "preparation-request.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		_, _, err = f.tryApply(t, plan)
		fleetStorageRefused(t, err, "bytes differ from the accepted sha256: digest")
		f.requireNothingEnrolled(t)
	})
	t.Run("another state directory", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := f.plan(t, f.request(t))
		t.Setenv("URNETWORK_STATE_DIR", f.state+"-other")
		_, _, err := f.tryApply(t, plan)
		fleetStorageRefused(t, err, "URNETWORK_STATE_DIR")
		f.requireNothingEnrolled(t)
	})
	t.Run("a request cover is not a plan", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		_, _, err := f.tryApply(t, f.request(t))
		fleetStorageRefused(t, err, fleetStoragePlanSchema)
		f.requireNothingEnrolled(t)
	})
}

// A retained name that is not a regular file is refused, not read: a FIFO at a
// retained path would otherwise block the command.
func TestFleetStorageRetainedNamesMustBeRegularFiles(t *testing.T) {
	f := newFleetStorageFixture(t)
	plan := f.plan(t, f.request(t))
	var cover fleetStorageCover
	fleetStorageDecode(t, plan.Path, &cover)
	if err := os.Remove(cover.Native.Path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(cover.Native.Path, 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.tryApply(t, plan)
	fleetStorageRefused(t, err, "not a regular file")
	f.requireNothingEnrolled(t)
}

// A FIFO at the request cover is refused by the next request instead of blocking
// the command on a read that has no writer.
func TestFleetStorageRetainedRequestMustBeARegularFile(t *testing.T) {
	f := newFleetStorageFixture(t)
	request := f.request(t)
	if err := os.Remove(request.Path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(request.Path, 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.run(t, f.requestArgs()...)
	fleetStorageRefused(t, err, "not a regular file")
}

// A FIFO at a publication name is refused by the publisher instead of blocking
// the command on a read that has no writer.
func TestFleetStoragePublicationMustBeARegularFile(t *testing.T) {
	f := newFleetStorageFixture(t)
	request := f.request(t)
	if err := unix.Mkfifo(filepath.Join(f.custody, "preparation-plan.json"), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.tryPlan(t, request)
	fleetStorageRefused(t, err, "not a regular file")
}

// The bound is inclusive: a file exactly at it is read, and one byte past it is
// refused rather than authenticated by a digest that covers only its prefix.
func TestFleetStoragePinnedReadBound(t *testing.T) {
	directory := t.TempDir()
	at := bytes.Repeat([]byte("x"), fleetStorageMaxFileBytes)
	atPath := filepath.Join(directory, "at.json")
	if err := os.WriteFile(atPath, at, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := fleetStorageRead(durablevolume.Reference{Path: atPath, Sha256: fleetStorageDigest(at)}); err != nil {
		t.Fatalf("a file exactly at the bound was refused: %v", err)
	}
	over := bytes.Repeat([]byte("x"), fleetStorageMaxFileBytes+1)
	overPath := filepath.Join(directory, "over.json")
	if err := os.WriteFile(overPath, over, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := fleetStorageRead(durablevolume.Reference{Path: overPath, Sha256: fleetStorageDigest(over)})
	fleetStorageRefused(t, err, "larger than")
}

// Applies one member's accepted plan exactly as the command does, so a test can
// hold the state a real interruption leaves: one directory complete, the other
// still as fresh as the plan found it.
func (self *fleetStorageFixture) applyMember(t *testing.T, plan durablevolume.Reference, member string) {
	t.Helper()
	var cover fleetStorageCover
	fleetStorageDecode(t, plan.Path, &cover)
	reference := cover.Recovery
	if member == "native" {
		reference = cover.Native
	}
	if _, err := durablepath.ApplyOwnerLocalPreparation(self.ctx, reference, fleetStorageAdapter()); err != nil {
		t.Fatalf("applying the %s member: %v", member, err)
	}
}

// The declaration appears only once every directory is complete. A run that
// finished one member keeps what it wrote and the same plan continues through
// each control journal to the combined declaration.
func TestFleetStoragePartialApplyExposesNoDeclaration(t *testing.T) {
	f := newFleetStorageFixture(t)
	plan := f.plan(t, f.request(t))
	f.applyMember(t, plan, "recovery")
	combined := filepath.Join(f.custody, "durable-volumes.json")
	if _, err := os.Lstat(combined); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("one member's apply published a declaration: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.recoveryRoot(), "initialized")); err != nil {
		t.Fatalf("the finished directory did not keep its custody: %v", err)
	}
	recoveryOnly := fleetStorageRootAttributeValues(t, f.recoveryRoot())
	result, _, err := f.tryApply(t, plan)
	if err != nil {
		t.Fatal("the same plan did not continue: ", err)
	}
	if !reflect.DeepEqual(recoveryOnly, fleetStorageRootAttributeValues(t, f.recoveryRoot())) {
		t.Fatal("continuing changed the finished directory's custody")
	}
	if _, err := durablevolume.LoadOwnerLocal(result.Declaration); err != nil {
		t.Fatal(err)
	}
}

func fleetStorageRootAttributeValues(t *testing.T, root string) map[string]string {
	t.Helper()
	file, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	values := map[string]string{}
	for _, name := range fleetStorageRootAttributes(t, root) {
		buffer := make([]byte, 8192)
		count, err := durablesys.GetAttribute(int(file.Fd()), name, buffer)
		if err != nil {
			t.Fatal(err)
		}
		values[name] = string(buffer[:count])
	}
	return values
}

// Before any apply the only thing to lose is the request: the published way to
// correct one really works, while the same removal after an apply is refused.
func TestFleetStorageStartsOverOnlyBeforeAnyApply(t *testing.T) {
	f := newFleetStorageFixture(t)
	f.plan(t, f.request(t))
	f.requireNothingEnrolled(t)
	if err := os.RemoveAll(f.custody); err != nil {
		t.Fatal(err)
	}
	args := f.requestArgs()
	args[len(args)-1] = "--evidence=Corrected: a new fleet, and no other machine holds its keys."
	request, _, err := f.run(t, args...)
	if err != nil {
		t.Fatal("a corrected request was refused: ", err)
	}
	result, _, err := f.tryApply(t, f.plan(t, request))
	if err != nil {
		t.Fatal("a corrected request did not prepare: ", err)
	}
	if _, err := durablevolume.LoadOwnerLocal(result.Declaration); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.custody); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.run(t, args...)
	fleetStorageRefused(t, err, "can't be prepared as new")
}

// A published declaration is never replaced: other bytes under its name stop apply.
func TestFleetStorageNeverReplacesAPublishedDeclaration(t *testing.T) {
	f := newFleetStorageFixture(t)
	plan := f.plan(t, f.request(t))
	path := filepath.Join(f.custody, "durable-volumes.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.tryApply(t, plan)
	fleetStorageRefused(t, err, "holds no declaration from this plan's apply")
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "{}\n" {
		t.Fatalf("it was replaced: %q %v", raw, err)
	}
}

// A published name holds complete private bytes, under any interleaving: the same
// bytes are a lost acknowledgement, and other bytes never take its place.
func TestFleetStoragePublishNeverReplacesAndNeverTears(t *testing.T) {
	path := filepath.Join(t.TempDir(), "published.json")
	raw := bytes.Repeat([]byte("exact bytes\n"), 4096)
	results := make(chan error, 8)
	for range cap(results) {
		go func() { results <- fleetStoragePublish(path, raw) }()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Fatal("publishing the same bytes refused: ", err)
		}
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("published mode: %v %v", info, err)
	}
	fleetStorageRefused(t, fleetStoragePublish(path, []byte("other")), "already exists with other contents")
	published, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(published, raw) {
		t.Fatalf("the published bytes changed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("publishing left %v: %v", entries, err)
	}
}

// The command never reaches for a fleet: a dispatch that loaded --manifest would
// refuse here for a reason unrelated to the request.
func TestFleetCommandRoutesStorageBeforeAnyManifest(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	opts, err := parseArgsForTestErr([]string{"fleet", "storage", "plan", "--request=/absent-request.json", "--request-sha256=" + fleetStorageTestDigest})
	if err != nil {
		t.Fatal(err)
	}
	err = fleetCommand(opts)
	if err == nil || !strings.Contains(err.Error(), "/absent-request.json") {
		t.Fatalf("fleet storage plan did not reach its own request: %v", err)
	}
}

// A file at the combined declaration path belongs to a completed run of this same
// command: any other content there is refused before either root is enrolled, and
// the declaration a completed run published is still returned when its
// acknowledgement was lost.
func TestFleetStorageRefusesAStrayCombinedDeclaration(t *testing.T) {
	t.Run("a stray file before any apply", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := f.plan(t, f.request(t))
		path := filepath.Join(f.custody, fleetStorageDeclarationFile)
		if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_, _, err := f.tryApply(t, plan)
		fleetStorageRefused(t, err, "holds no declaration from this plan's apply")
		f.requireNothingEnrolledExceptDeclaration(t)
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "{}\n" {
			t.Fatalf("the planted file was changed: %q %v", raw, err)
		}
	})
	t.Run("a lost acknowledgement", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		plan := f.plan(t, f.request(t))
		first, _, err := f.tryApply(t, plan)
		if err != nil {
			t.Fatal("valid apply refused: ", err)
		}
		if first.Declaration.Path != filepath.Join(f.custody, fleetStorageDeclarationFile) {
			t.Fatalf("apply published %s, not the combined declaration", first.Declaration.Path)
		}
		published, err := os.ReadFile(first.Declaration.Path)
		if err != nil {
			t.Fatal(err)
		}
		second, _, err := f.tryApply(t, plan)
		if err != nil {
			t.Fatalf("the same command was refused after it had completed: %v", err)
		}
		if second.Declaration != first.Declaration {
			t.Fatalf("the repeat returned %+v, not %+v", second.Declaration, first.Declaration)
		}
		if raw, err := os.ReadFile(first.Declaration.Path); err != nil || !bytes.Equal(raw, published) {
			t.Fatalf("the declaration changed: %v", err)
		}
	})
}

// Each request pins its former-writer fence by digest, and each member apply
// reads that fence. A missing or altered fence is refused before either root is
// enrolled, and the file is left as the test made it.
func TestFleetStorageAuthenticatesEveryFormerWriterFence(t *testing.T) {
	for _, member := range []string{"recovery", "native"} {
		for _, test := range []struct {
			name   string
			change func(*testing.T, string)
		}{
			{"altered", func(t *testing.T, path string) {
				var fence durablevolume.PreparationFence
				fleetStorageDecode(t, path, &fence)
				fence.Evidence = "changed after the request was pinned"
				fleetStorageRewrite(t, path, fence)
			}},
			{"missing", func(t *testing.T, path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}},
		} {
			t.Run(test.name+"/"+member, func(t *testing.T) {
				f := newFleetStorageFixture(t)
				plan := f.plan(t, f.request(t))
				path := filepath.Join(f.custody, member, "former-writer.json")
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				test.change(t, path)
				after, err := os.ReadFile(path)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				_, _, err = f.tryApply(t, plan)
				if err == nil {
					t.Fatal("a fence the request does not pin was accepted")
				}
				f.requireNothingEnrolled(t)
				if now, err := os.ReadFile(path); test.name == "missing" && !errors.Is(err, os.ErrNotExist) || test.name != "missing" && (err != nil || !bytes.Equal(now, after)) {
					t.Fatalf("the fence was not left as the test made it: %q %v", now, err)
				}
				if test.name == "altered" && bytes.Equal(before, after) {
					t.Fatal("the test did not change the fence")
				}
			})
		}
	}
}

// The member apply reads its former-writer fence under a 64 KiB bound
// (durablevolume/preparation_plan_linux.go, preparationAdmission.fence), below the
// bound this preflight reads pinned files with. A fence that keeps every field
// and is padded past that bound is refused by plan and by apply with nothing
// enrolled, instead of passing here and being refused inside one member after the
// other root was enrolled.
func TestFleetStorageRefusesAFenceOverTheAppliesReadBound(t *testing.T) {
	// Leaves the fence one JSON value and crosses the bound with trailing
	// whitespace, which a decoder accepts, so only the bound can refuse it.
	paddedFence := func(t *testing.T, f *fleetStorageFixture, member string, size int) string {
		t.Helper()
		path := filepath.Join(f.custody, member, "former-writer.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if size < len(raw) {
			t.Fatalf("the request wrote a %d-byte fence and the test pads to %d", len(raw), size)
		}
		raw = append(raw, bytes.Repeat([]byte(" "), size-len(raw))...)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		var fence durablevolume.PreparationFence
		if err := fleetStorageDecodeStrict(path, raw, &fence); err != nil {
			t.Fatalf("the padded fence no longer decodes: %v", err)
		}
		return durablefixture.Digest(raw)
	}
	for _, member := range []string{"recovery", "native"} {
		t.Run("plan/"+member, func(t *testing.T) {
			// The plan step reads this fence inside the library plan, under the
			// same bound the member apply uses, so it refuses there with that
			// read's message and enrolls nothing.
			f := newFleetStorageFixture(t)
			request := f.request(t)
			digest := paddedFence(t, f, member, 64*1024+1)
			cover := f.editRequest(t, request, member, func(value *durablevolume.PreparationRequest) { value.FormerWriterFence.Sha256 = digest })
			_, _, err := f.tryPlan(t, cover)
			f.requireNothingEnrolled(t)
			fleetStorageRefused(t, err, "exceeds its size bound")
		})
		t.Run("apply/"+member, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			plan := f.plan(t, f.request(t))
			digest := paddedFence(t, f, member, 64*1024+1)
			edited := f.editPlanRequest(t, plan, member, func(value *durablevolume.PreparationRequest) { value.FormerWriterFence.Sha256 = digest })
			_, _, err := f.tryApply(t, edited)
			f.requireNothingEnrolled(t)
			fleetStorageRefused(t, err, "the member apply reads at most 65536")
		})
		t.Run("bound/"+member, func(t *testing.T) {
			// The bound itself admits the fence, so the padding is not what the
			// refusals above are made of.
			f := newFleetStorageFixture(t)
			request := f.request(t)
			digest := paddedFence(t, f, member, 64*1024)
			cover := f.editRequest(t, request, member, func(value *durablevolume.PreparationRequest) { value.FormerWriterFence.Sha256 = digest })
			if _, _, err := f.tryPlan(t, cover); err != nil {
				t.Fatalf("a fence at the apply's bound was refused: %v", err)
			}
		})
	}
}

// A request that names the combined declaration as its own would publish a
// one-root document over the file the combine step owns. Plan and apply both
// refuse it before either root is enrolled, and the edited request is left
// exactly as it was pinned.
func TestFleetStorageRefusesARequestDeclaringTheCombinedPath(t *testing.T) {
	for _, member := range []string{"recovery", "native"} {
		pinned := func(t *testing.T, cover *fleetStorageCover, name string) durablevolume.Reference {
			t.Helper()
			if name == "native" {
				return cover.Native
			}
			return cover.Recovery
		}
		t.Run("plan/"+member, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			cover := f.editRequest(t, f.request(t), member, func(value *durablevolume.PreparationRequest) {
				value.DeclarationPath = filepath.Join(f.state, fleetStorageCustodyDirectory, fleetStorageDeclarationFile)
			})
			var requests fleetStorageCover
			fleetStorageDecode(t, cover.Path, &requests)
			before, err := os.ReadFile(pinned(t, &requests, member).Path)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = f.tryPlan(t, cover)
			fleetStorageRefused(t, err, "the request command writes")
			f.requireNothingEnrolled(t)
			if after, err := os.ReadFile(pinned(t, &requests, member).Path); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("the edited request was changed: %v", err)
			}
		})
		t.Run("apply/"+member, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			edited := f.editPlanRequest(t, f.plan(t, f.request(t)), member, func(value *durablevolume.PreparationRequest) {
				value.DeclarationPath = filepath.Join(f.state, fleetStorageCustodyDirectory, fleetStorageDeclarationFile)
			})
			var plans fleetStorageCover
			fleetStorageDecode(t, edited.Path, &plans)
			request := plans.Request
			if request == nil {
				t.Fatal("the edited plan names no request")
			}
			var requests fleetStorageCover
			fleetStorageDecode(t, request.Path, &requests)
			before, err := os.ReadFile(pinned(t, &requests, member).Path)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = f.tryApply(t, edited)
			fleetStorageRefused(t, err, "the request command writes")
			f.requireNothingEnrolled(t)
			if after, err := os.ReadFile(pinned(t, &requests, member).Path); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("the edited request was changed: %v", err)
			}
		})
	}
}

// `plan` runs the same read-only preflight as `apply`, so a retained plan whose
// staged source is gone is refused at plan time instead of being handed back with
// an apply command that apply refuses. An intact retained plan is unchanged.
func TestFleetStoragePlanChecksARetainedPlan(t *testing.T) {
	t.Run("a deleted staged source", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		cover := f.request(t)
		plan := f.plan(t, cover)
		var plans fleetStorageCover
		fleetStorageDecode(t, plan.Path, &plans)
		var retained durablevolume.PreparationPlan
		fleetStorageDecode(t, plans.Native.Path, &retained)
		if len(retained.Sources) == 0 {
			t.Fatal("the native plan staged no source to delete")
		}
		staged := retained.Sources[0].Path
		if err := os.Remove(staged); err != nil {
			t.Fatal(err)
		}
		_, hint, err := f.tryPlan(t, cover)
		if err == nil {
			t.Fatalf("a retained plan with a missing source was reported as usable:\n%s", hint)
		}
		if !strings.Contains(err.Error(), "no such file") {
			t.Fatalf("refused for another reason: %v", err)
		}
		if strings.Contains(hint, "provider fleet storage apply") {
			t.Fatalf("a refused plan printed an apply command:\n%s", hint)
		}
		if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the deleted source was put back: %v", err)
		}
		f.requireNothingEnrolled(t)
	})
	t.Run("an intact retained plan", func(t *testing.T) {
		f := newFleetStorageFixture(t)
		cover := f.request(t)
		first, firstHint, err := f.tryPlan(t, cover)
		if err != nil {
			t.Fatal(err)
		}
		second, secondHint, err := f.tryPlan(t, cover)
		if err != nil {
			t.Fatalf("the intact retained plan was refused: %v", err)
		}
		if first != second || firstHint != secondHint {
			t.Fatalf("the retained plan changed:\n%+v %+v\n%s\n%s", first, second, firstHint, secondHint)
		}
	})
}

// The plan file carries its final newline, and apply reads the whole file against
// the request's bound. A plan whose compact form equals that bound has no room
// for the newline, and planning refuses it instead of publishing it a byte over.
func TestFleetStoragePlanRefusesAPlanOverItsWrittenLimit(t *testing.T) {
	f := newFleetStorageFixture(t)
	cover := f.request(t)
	var requests fleetStorageCover
	fleetStorageDecode(t, cover.Path, &requests)
	reference := requests.Recovery
	var request durablevolume.PreparationRequest
	fleetStorageDecode(t, reference.Path, &request)
	// The limit is part of the plan's own request bytes, so the length of the
	// plan and the limit it has to equal are found together: each probe plans,
	// then names the previous plan's compact length, until the bound covers the
	// compact form and no longer the newline.
	var raw []byte
	limit, compact := request.Limits.MaxPlanBytes, 0
	for attempt := 0; attempt < 8; attempt++ {
		request.Limits.MaxPlanBytes = limit
		encoded, err := json.MarshalIndent(request, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		raw = append(encoded, '\n')
		if err := os.WriteFile(reference.Path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		planned, err := durablepath.PlanOwnerLocalPreparation(f.ctx, durablevolume.Reference{Path: reference.Path, Sha256: fleetStorageDigest(raw)}, fleetStorageAdapter())
		if err != nil {
			if !strings.Contains(err.Error(), "reviewed byte capacity") {
				t.Fatalf("planning with a %d byte limit: %v", limit, err)
			}
			break
		}
		encoded, err = json.Marshal(planned)
		if err != nil {
			t.Fatal(err)
		}
		compact = len(encoded)
		if uint64(compact) == limit {
			t.Fatalf("planning admitted a plan whose written form is %d bytes against a %d byte limit", compact+1, limit)
		}
		limit = uint64(compact)
	}
	if uint64(compact) != limit || limit < 4096 {
		t.Fatalf("the compact plan is %d bytes and its limit %d, so the boundary case was not reached", compact, limit)
	}
	if uint64(compact+1) <= limit {
		t.Fatalf("the written plan is %d bytes against a %d byte limit", compact+1, limit)
	}
	requests.Recovery.Sha256 = fleetStorageDigest(raw)
	pinned := durablevolume.Reference{Path: cover.Path, Sha256: fleetStorageRewrite(t, cover.Path, requests)}
	_, hint, err := f.tryPlan(t, pinned)
	if err == nil {
		t.Fatalf("a plan one byte over its request's bound was reported as usable:\n%s", hint)
	}
	if !strings.Contains(err.Error(), "reviewed byte capacity") {
		t.Fatalf("refused for another reason: %v", err)
	}
	if strings.Contains(hint, "provider fleet storage apply") {
		t.Fatalf("a refused plan printed an apply command:\n%s", hint)
	}
	if _, err := os.Lstat(filepath.Join(f.custody, "recovery", fleetStoragePlanFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused plan was published: %v", err)
	}
	f.requireNothingEnrolled(t)
}

// storage's stdout is the one document an operator saves, so its advice goes to
// the process's own stderr. initGlog points os.Stderr at os.Stdout before the
// dispatch; the two assignments below reproduce that, with the document on a
// pipe and the advice in a buffer.
func TestFleetStorageKeepsItsAdviceOffStdout(t *testing.T) {
	f := newFleetStorageFixture(t)
	opts, err := parseArgsForTestErr(append([]string{"fleet", "storage"}, f.requestArgs()...))
	if err != nil {
		t.Fatal(err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// os.Stderr stays as it is: background loggers read it at any moment, so
	// swapping it here is a data race.
	savedStdout, savedProcess := os.Stdout, processStderr
	var advice bytes.Buffer
	os.Stdout, processStderr = write, &advice
	defer func() { os.Stdout, processStderr = savedStdout, savedProcess }()
	commandErr := fleetCommand(opts)
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	document, err := io.ReadAll(read)
	if err != nil {
		t.Fatal(err)
	}
	if commandErr != nil {
		t.Fatal(commandErr)
	}
	var reference durablevolume.Reference
	if err := json.Unmarshal(document, &reference); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, document)
	}
	if !strings.Contains(advice.String(), "provider fleet storage plan --request="+fleetShellQuote(reference.Path)) {
		t.Fatalf("the advice did not reach the process stderr:\n%s", advice.String())
	}
}

// The pinned module's journal opener reads the journal a real mount holds; this
// module's synthetic host facts are invisible to it. So the handoff is checked
// here on a real approved mount, and skips where the host has none.
func TestFleetStoragePreparedNativeJournalOpensWithThePinnedJournal(t *testing.T) {
	real, ok := newFleetRealDurableFixture(t, t.Context(), filepath.Join(t.TempDir(), "anchor"))
	if !ok {
		t.Skip("no approved durable mount on this host")
	}
	config, err := durablevolume.LoadOwnerLocal(real.Reference)
	if err != nil {
		t.Fatal(err)
	}
	volume := config.Volumes[0]
	// The state directory sits beside the real root, on the mount the
	// declaration names; /tmp is its own filesystem, so it can't be there.
	state, err := os.MkdirTemp(filepath.Dir(real.Roots[0]), "storage-state-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	t.Setenv("URNETWORK_STATE_DIR", state)
	f := &fleetStorageFixture{ctx: t.Context(), volume: volume, state: state, custody: filepath.Join(state, "fleet-custody")}
	declaration := f.prepare(t)
	journal, err := snchain.OpenOwnerLocalJournal(durablevolume.WithReference(t.Context(), declaration), f.nativeRoot())
	if err != nil {
		t.Fatal("the pinned journal opener does not open the prepared journal: ", err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
}

// A request names its member's custody files, and the other member's apply
// writes its own at fixed names. A request edited to name a file the other member
// owns plans cleanly, but its apply could only refuse after the first root is
// enrolled. Plan and apply refuse it before either root is touched.
func TestFleetStorageRefusesARequestNamingAnotherMembersFiles(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*fleetStorageFixture, *durablevolume.PreparationRequest)
	}{
		{"declaration", func(f *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.DeclarationPath = filepath.Join(f.custody, "recovery", fleetStorageDeclarationFile)
		}},
		{"control journal", func(f *fleetStorageFixture, value *durablevolume.PreparationRequest) {
			value.ControlPath = filepath.Join(f.custody, "recovery", "preparation.jsonl")
		}},
	} {
		t.Run("plan/"+test.name, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			cover := f.editRequest(t, f.request(t), "native", func(value *durablevolume.PreparationRequest) { test.edit(f, value) })
			_, hint, err := f.tryPlan(t, cover)
			fleetStorageRefused(t, err, "the request command writes")
			if strings.Contains(hint, "provider fleet storage apply") {
				t.Fatalf("a refused plan printed an apply command:\n%s", hint)
			}
			f.requireNothingEnrolled(t)
		})
		t.Run("apply/"+test.name, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			plan := f.editPlanRequest(t, f.plan(t, f.request(t)), "native", func(value *durablevolume.PreparationRequest) { test.edit(f, value) })
			_, _, err := f.tryApply(t, plan)
			fleetStorageRefused(t, err, "the request command writes")
			f.requireNothingEnrolled(t)
		})
	}
}

// The plan records each directory it admitted. A later member's directory that
// was replaced after the plan would stop that member's apply only after the
// first root is enrolled, and a replaced directory can't be put back. Apply
// refuses it before either root is touched.
func TestFleetStorageApplyRefusesAReplacedLaterDirectory(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*testing.T, string)
	}{
		{"replaced", func(t *testing.T, path string) {
			if err := os.Rename(path, path+".original"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{"another private mode", func(t *testing.T, path string) {
			if err := os.Chmod(path, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(path, 0700) })
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			plan := f.plan(t, f.request(t))
			test.change(t, f.nativeRoot())
			_, _, err := f.tryApply(t, plan)
			fleetStorageRefused(t, err, "changed since it was planned")
			f.requireNothingEnrolled(t)
		})
	}
}

// One root is applied and the other is not when a stray file appears at the
// combined declaration. The refusal must not tell the operator to act "before any
// apply has run", and the step it names must let the same apply finish.
func TestFleetStorageStrayCombinedDeclarationAfterOneApply(t *testing.T) {
	f := newFleetStorageFixture(t)
	plan := f.plan(t, f.request(t))
	f.applyMember(t, plan, "recovery")
	if _, err := os.Lstat(filepath.Join(f.custody, "recovery", fleetStorageDeclarationFile)); err != nil {
		t.Fatalf("the first root was not applied: %v", err)
	}
	combined := filepath.Join(f.custody, fleetStorageDeclarationFile)
	if err := os.WriteFile(combined, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.tryApply(t, plan)
	fleetStorageRefused(t, err, "holds no declaration from this plan's apply")
	if strings.Contains(err.Error(), "before any apply has run") || strings.Contains(err.Error(), "Before any apply has run") {
		t.Fatalf("the guidance is for a state this is not in: %v", err)
	}
	if !strings.Contains(err.Error(), "remove only "+fleetShellQuote(combined)) {
		t.Fatalf("the guidance does not name the one file to remove: %v", err)
	}
	if raw, err := os.ReadFile(combined); err != nil || string(raw) != "{}\n" {
		t.Fatalf("the planted file was changed: %q %v", raw, err)
	}
	if err := os.Remove(combined); err != nil {
		t.Fatal(err)
	}
	result, _, err := f.tryApply(t, plan)
	if err != nil {
		t.Fatalf("the named step did not let apply finish: %v", err)
	}
	if _, err := durablevolume.LoadOwnerLocal(result.Declaration); err != nil {
		t.Fatal(err)
	}
}

// Each fence is validated as the member apply validates it, for both members,
// before either root is enrolled. A fence whose fields were replaced and whose
// digest was re-pinned by hand refuses the retained plan and the apply, and the
// roots stay as fresh as they were.
func TestFleetStorageValidatesEveryFormerWriterFence(t *testing.T) {
	for _, member := range []string{"recovery", "native"} {
		for _, test := range []struct {
			name   string
			change func(*durablevolume.PreparationFence)
		}{
			{"former writers running", func(fence *durablevolume.PreparationFence) { fence.FormerWritersStopped = false }},
			{"previous owner state", func(fence *durablevolume.PreparationFence) { fence.NoPreviousOwnerState = false }},
			{"no evidence", func(fence *durablevolume.PreparationFence) { fence.Evidence = " " }},
			{"another purpose", func(fence *durablevolume.PreparationFence) { fence.Purpose = "restore" }},
		} {
			// Only the field checks can refuse this: the file's digest is re-pinned
			// all the way up, as a hand-edited input would arrive.
			edited := func(t *testing.T, f *fleetStorageFixture, plan durablevolume.Reference) durablevolume.Reference {
				t.Helper()
				path := filepath.Join(f.custody, member, "former-writer.json")
				var fence durablevolume.PreparationFence
				fleetStorageDecode(t, path, &fence)
				test.change(&fence)
				digest := fleetStorageRewrite(t, path, fence)
				return f.editPlanRequest(t, plan, member, func(request *durablevolume.PreparationRequest) {
					request.FormerWriterFence.Sha256 = digest
				})
			}
			t.Run("plan/"+member+"/"+test.name, func(t *testing.T) {
				f := newFleetStorageFixture(t)
				request := f.request(t)
				cover := edited(t, f, f.plan(t, request))
				var plans fleetStorageCover
				fleetStorageDecode(t, cover.Path, &plans)
				if plans.Request == nil {
					t.Fatal("the edited plan names no request")
				}
				_, _, err := f.tryPlan(t, *plans.Request)
				fleetStorageRefused(t, err, "former-writer fence for")
				f.requireNothingEnrolled(t)
			})
			t.Run("apply/"+member+"/"+test.name, func(t *testing.T) {
				f := newFleetStorageFixture(t)
				request := f.request(t)
				cover := edited(t, f, f.plan(t, request))
				_, _, err := f.tryApply(t, cover)
				fleetStorageRefused(t, err, "former-writer fence for")
				f.requireNothingEnrolled(t)
			})
		}
	}
}

// The plan records each root's identity, not its contents. A file added to a
// fresh root after planning is refused by plan and by apply, for either member,
// while both roots are still as fresh as the plan found them.
func TestFleetStorageRefusesATargetThatIsNoLongerEmpty(t *testing.T) {
	for _, member := range []string{"recovery", "native"} {
		root := func(f *fleetStorageFixture) string {
			if member == "native" {
				return f.nativeRoot()
			}
			return f.recoveryRoot()
		}
		t.Run("plan/"+member, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			request := f.request(t)
			f.plan(t, request)
			blocker := filepath.Join(root(f), "added-after-planning")
			if err := os.WriteFile(blocker, nil, 0600); err != nil {
				t.Fatal(err)
			}
			_, _, err := f.tryPlan(t, request)
			fleetStorageRefused(t, err, "is not empty")
			f.requireNothingEnrolled(t)
			if _, err := os.Lstat(blocker); err != nil {
				t.Fatalf("the planted file was changed: %v", err)
			}
		})
		t.Run("apply/"+member, func(t *testing.T) {
			f := newFleetStorageFixture(t)
			plan := f.plan(t, f.request(t))
			blocker := filepath.Join(root(f), "added-after-planning")
			if err := os.WriteFile(blocker, nil, 0600); err != nil {
				t.Fatal(err)
			}
			_, _, err := f.tryApply(t, plan)
			fleetStorageRefused(t, err, "is not empty")
			f.requireNothingEnrolled(t)
			if raw, err := os.ReadFile(blocker); err != nil || len(raw) != 0 {
				t.Fatalf("the planted file was changed: %q %v", raw, err)
			}
		})
	}
}

// A root that already carries this plan's recorded apply progress still plans
// and applies: a replay after a lost reply and a resume after an interruption
// both continue through the plan instead of stopping on the root's contents.
func TestFleetStorageAcceptsRecordedApplyProgress(t *testing.T) {
	f := newFleetStorageFixture(t)
	request := f.request(t)
	plan := f.plan(t, request)
	f.applyMember(t, plan, "recovery")
	// The retained plan is offered with the finished member in place, exactly as
	// repeating plan and apply does.
	retained, _, err := f.tryPlan(t, request)
	if err != nil {
		t.Fatalf("plan refused a root holding this plan's apply: %v", err)
	}
	result, _, err := f.tryApply(t, retained)
	if err != nil {
		t.Fatalf("apply refused a root holding this plan's apply: %v", err)
	}
	if _, err := durablevolume.LoadOwnerLocal(result.Declaration); err != nil {
		t.Fatal(err)
	}
	// The completed command is repeatable: both roots hold this plan's progress.
	replay, _, err := f.tryApply(t, retained)
	if err != nil {
		t.Fatalf("the completed command was refused on replay: %v", err)
	}
	if replay.Declaration != result.Declaration {
		t.Fatalf("the replay returned %+v, not %+v", replay.Declaration, result.Declaration)
	}
}

// The member apply opens its control journal first, and with no journal there it
// requires its marker, lease and declaration absent before its first write. A
// plan records a directory's identity, not its contents, so a file added to a
// member's custody directory after planning passes every other check. Plan and
// apply refuse it for either member while both roots are still as fresh as the
// plan found them.
func TestFleetStorageRefusesAMemberFileCreatedAfterThePlan(t *testing.T) {
	for _, member := range []string{"recovery", "native"} {
		for _, name := range []string{"identity", "root.lease", fleetStorageDeclarationFile} {
			plant := func(t *testing.T, f *fleetStorageFixture) string {
				t.Helper()
				path := filepath.Join(f.custody, member, name)
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			requireUnchanged := func(t *testing.T, path string) {
				t.Helper()
				if raw, err := os.ReadFile(path); err != nil || len(raw) != 0 {
					t.Fatalf("the planted file was changed: %q %v", raw, err)
				}
			}
			t.Run("plan/"+member+"/"+name, func(t *testing.T) {
				f := newFleetStorageFixture(t)
				request := f.request(t)
				f.plan(t, request)
				blocker := plant(t, f)
				_, _, err := f.tryPlan(t, request)
				fleetStorageRefused(t, err, blocker)
				f.requireNothingEnrolledExcept(t, blocker)
				requireUnchanged(t, blocker)
			})
			t.Run("apply/"+member+"/"+name, func(t *testing.T) {
				f := newFleetStorageFixture(t)
				plan := f.plan(t, f.request(t))
				blocker := plant(t, f)
				_, _, err := f.tryApply(t, plan)
				fleetStorageRefused(t, err, blocker)
				f.requireNothingEnrolledExcept(t, blocker)
				requireUnchanged(t, blocker)
			})
		}
	}
}
