package main

// Tests for `provider head-status`. The wording and the epoch arithmetic are
// fixed numbers, and the chain read runs against the shared local fixture: no
// public network, no clock and no sleep decides a result.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/docopt/docopt-go"
)

func TestHeadBindingEpochState(t *testing.T) {
	if state, _ := headBindingEpochState(headStatusBinding{}, 15, true); state != headBindingNone {
		t.Fatalf("unbound state = %q", state)
	}
	// the epoch could not be read: the window is stated without a comparison
	if state, remaining := headBindingEpochState(headStatusBinding{Present: true, ValidFromEpoch: 10, ValidToEpoch: 20}, 15, false); state != "" || remaining != 0 {
		t.Fatalf("unknown epoch state = %q, %d", state, remaining)
	}
	if state, remaining := headBindingEpochState(headStatusBinding{Present: true, ValidFromEpoch: 10, ValidToEpoch: 20}, 9, true); state != headBindingStarts || remaining != 1 {
		t.Fatalf("future binding = %q, %d", state, remaining)
	}
	if state, remaining := headBindingEpochState(headStatusBinding{Present: true, ValidFromEpoch: 10, ValidToEpoch: 20}, 10, true); state != headBindingNow || remaining != 10 {
		t.Fatalf("first epoch = %q, %d", state, remaining)
	}
	if state, remaining := headBindingEpochState(headStatusBinding{Present: true, ValidFromEpoch: 10, ValidToEpoch: 20}, 20, true); state != headBindingNow || remaining != 0 {
		t.Fatalf("last epoch = %q, %d", state, remaining)
	}
	if state, _ := headBindingEpochState(headStatusBinding{Present: true, ValidFromEpoch: 10, ValidToEpoch: 20}, 21, true); state != headBindingEnded {
		t.Fatalf("past binding = %q", state)
	}
}

func headStatusTestRead() headStatusRead {
	return headStatusRead{
		ManifestMember:      true,
		SeatRegistered:      true,
		UID:                 7,
		CommitmentPublished: true,
		CommitmentCurrent:   true,
		CommitmentBlock:     100,
		Binding:             headStatusBinding{Present: true, Generation: 2, UID: 7, ValidFromEpoch: 10, ValidToEpoch: 20},
		CurrentEpoch:        15,
		CurrentEpochRead:    true,
	}
}

func TestHeadStatusReport(t *testing.T) {
	report := newHeadStatusReport("0x59", headStatusTestRead())
	if !report.HeadTier || report.BindingState != headBindingNow || report.EpochsRemaining == nil || *report.EpochsRemaining != 5 {
		t.Fatalf("report = %+v", report)
	}
	if report.Next != "Nothing to do. Re-sign before epoch 20." {
		t.Fatalf("next = %q", report.Next)
	}
	lines := strings.Join(headStatusLines(report), "\n")
	for _, want := range []string{
		"Head tier:   yes. This node earns in the head tier now.",
		"Fleet seat:  registered, UID 7.",
		"Commitment:  published at block 100, and it matches this manifest generation.",
		"Binding:     in effect now, epoch 10 to 20. 5 epochs left before renewal.",
		"Next:        Nothing to do. Re-sign before epoch 20.",
	} {
		if !strings.Contains(lines, want) {
			t.Fatalf("missing %q:\n%s", want, lines)
		}
	}

	// one epoch left is the moment to renew, and it is singular
	state := headStatusTestRead()
	state.Binding.ValidToEpoch = 16
	report = newHeadStatusReport("0x59", state)
	if report.Next != "Re-sign soon. Run `provider fleet bind` with a later --valid_to_epoch." {
		t.Fatalf("next at one epoch = %q", report.Next)
	}
	if !strings.Contains(strings.Join(headStatusLines(report), "\n"), "1 epoch left before renewal") {
		t.Fatalf("singular epoch missing:\n%s", strings.Join(headStatusLines(report), "\n"))
	}

	// a node with no binding yet
	state = headStatusTestRead()
	state.Binding = headStatusBinding{}
	report = newHeadStatusReport("0x59", state)
	if report.HeadTier || report.BindingState != headBindingNone || report.Next != "Not bound yet. Run `provider fleet bind`." {
		t.Fatalf("unbound report = %+v", report)
	}

	// a missing seat is the first thing to fix, even with a good binding
	state = headStatusTestRead()
	state.SeatRegistered = false
	report = newHeadStatusReport("0x59", state)
	if report.Next != "The fleet seat is not registered. Run `provider fleet register`." || report.UID != nil {
		t.Fatalf("seatless report = %+v", report)
	}

	// a binding to an older manifest generation asks for a publish
	state = headStatusTestRead()
	state.CommitmentCurrent = false
	report = newHeadStatusReport("0x59", state)
	if report.Next != "The commitment on chain is not this manifest generation. Run `provider fleet publish`." {
		t.Fatalf("stale commitment next = %q", report.Next)
	}
	if !strings.Contains(strings.Join(headStatusLines(report), "\n"), "belongs to a different manifest generation") {
		t.Fatalf("stale commitment line missing:\n%s", strings.Join(headStatusLines(report), "\n"))
	}

	// a node that is not in this fleet, and is not bound
	state = headStatusTestRead()
	state.ManifestMember, state.Binding = false, headStatusBinding{}
	report = newHeadStatusReport("0x59", state)
	if report.HeadTier || report.Next != "This node is not a member of the fleet manifest. Nothing to do for this node." {
		t.Fatalf("non-member report = %+v", report)
	}
	if !strings.Contains(strings.Join(headStatusLines(report), "\n"), "not a member of this fleet manifest") {
		t.Fatalf("non-member line missing:\n%s", strings.Join(headStatusLines(report), "\n"))
	}

	// a binding that starts later says when, and asks for nothing
	state = headStatusTestRead()
	state.CurrentEpoch, state.Binding.ValidFromEpoch = 8, 10
	report = newHeadStatusReport("0x59", state)
	if report.HeadTier || report.Next != "Nothing to do until epoch 10." {
		t.Fatalf("future report = %+v", report)
	}
	if !strings.Contains(strings.Join(headStatusLines(report), "\n"), "starts in 2 epochs") {
		t.Fatalf("future line missing:\n%s", strings.Join(headStatusLines(report), "\n"))
	}

	// an ended binding explains the fall back to the pool
	state = headStatusTestRead()
	state.CurrentEpoch = 21
	report = newHeadStatusReport("0x59", state)
	if report.HeadTier || report.Next != "The binding has ended. This node earns in the pool again. Run `provider fleet bind` to rejoin." {
		t.Fatalf("ended report = %+v", report)
	}
}

func TestParseHeadClientID(t *testing.T) {
	fromUUID, err := parseHeadClientID("01234567-89ab-cdef-0123-456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	fromHex, err := parseHeadClientID("0x0123456789abcdef0123456789abcdef")
	if err != nil || !bytes.Equal(fromUUID[:], fromHex[:]) {
		t.Fatalf("uuid %x, hex %x, %v", fromUUID, fromHex, err)
	}
	if _, err := parseHeadClientID("0x1234"); err == nil {
		t.Fatal("a short id parsed")
	}
}

// Without a manifest the answer is complete and needs no chain: an ordinary
// pool operator is not in the head tier.
func TestHeadStatusWithoutManifest(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	var out bytes.Buffer
	if code := headStatusCmd(docopt.Opts{}, &out); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	for _, want := range []string{"Head tier:   no. This node has no fleet manifest.", "Nothing to do. An ordinary pool operator is not in the head tier.", "--manifest=<path>"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if code := headStatusCmd(docopt.Opts{"--json": true}, &out); code != 0 {
		t.Fatalf("json exit %d", code)
	}
	var document map[string]any
	if err := json.Unmarshal(out.Bytes(), &document); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	next, nextIsString := document["next"].(string)
	if document["head_tier"] != false || !nextIsString || next == "" {
		t.Fatalf("document = %v", document)
	}
}

// The command grammar keeps every input optional, so the no-manifest answer
// needs no flags, and --json parses.
func TestMainUsageHeadStatus(t *testing.T) {
	parser := &docopt.Parser{HelpHandler: docopt.NoHelpHandler}
	opts, err := parser.ParseArgs(cliUsage(), []string{"head-status"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if selected, _ := opts.Bool("head-status"); !selected {
		t.Fatal("head-status command was lost")
	}
	opts, err = parser.ParseArgs(cliUsage(), []string{"head-status", "--manifest=fleet.json", "--substrate=wss://a", "--rpc=https://b", "--json"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if jsonMode, err := opts.Bool("--json"); err != nil || !jsonMode {
		t.Fatalf("head-status lost --json: %v, %v", jsonMode, err)
	}
	if fleetOpt(opts, "--manifest") != "fleet.json" || len(fleetOpts(opts, "--substrate")) != 1 || len(fleetOpts(opts, "--rpc")) != 1 {
		t.Fatalf("head-status lost an input: %+v", opts)
	}
}

func TestHeadStatusEndpointsOrder(t *testing.T) {
	flagged := []string{"https://flag.example"}
	if got := headStatusEndpoints(flagged, "https://env.example"); len(got) != 1 || got[0] != "https://flag.example" {
		t.Fatalf("a flag must win over the environment: %v", got)
	}
	got := headStatusEndpoints(nil, " https://a.example, ,https://b.example ")
	if len(got) != 2 || got[0] != "https://a.example" || got[1] != "https://b.example" {
		t.Fatalf("the environment list was not split in order: %v", got)
	}
	got = headStatusEndpoints(nil, "")
	if len(got) != len(HeadStatusDefaultEndpoints) || got[0] != HeadStatusDefaultEndpoints[0] {
		t.Fatalf("an empty environment must give the defaults: %v", got)
	}
	want := []string{"https://lite.chain.opentensor.ai", "https://entrypoint-finney.opentensor.ai", "https://archive.chain.opentensor.ai"}
	if len(got) != len(want) {
		t.Fatalf("the default list changed: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("the default order must be lite, entrypoint-finney, archive: %v", got)
		}
	}
	got[0] = "changed"
	if HeadStatusDefaultEndpoints[0] == "changed" {
		t.Fatal("the defaults list was handed out without a copy")
	}
}

// A binding in effect is not enough: an unregistered seat or a commitment of
// another manifest generation means the node is not in the head tier now.
func TestHeadStatusNeedsSeatAndCommitment(t *testing.T) {
	read := headStatusTestRead()
	read.SeatRegistered = false
	if report := newHeadStatusReport("0x59", read); report.HeadTier {
		t.Fatalf("an unregistered seat reported the head tier: %+v", report)
	}
	read = headStatusTestRead()
	read.CommitmentCurrent = false
	if report := newHeadStatusReport("0x59", read); report.HeadTier {
		t.Fatalf("a stale commitment reported the head tier: %+v", report)
	}
}

// A binding signed for an earlier manifest generation is not the head tier of
// the manifest the command read.
func TestHeadStatusIgnoresABindingOfAnotherGeneration(t *testing.T) {
	read := headStatusTestRead()
	read.ManifestGeneration = read.Binding.Generation + 1
	report := newHeadStatusReport("0x59", read)
	if report.HeadTier || !report.BindingStale {
		t.Fatalf("a stale binding reported the head tier: %+v", report)
	}
	if report.Next != "The binding was signed for an earlier manifest generation. Run `provider fleet bind`." {
		t.Fatalf("next = %q", report.Next)
	}
	read.ManifestGeneration = read.Binding.Generation
	if report := newHeadStatusReport("0x59", read); !report.HeadTier || report.BindingStale {
		t.Fatalf("a binding of this generation lost the head tier: %+v", report)
	}
}

// A binding that names another fleet seat than the registered one does not put
// the node in the head tier.
func TestHeadStatusIgnoresABindingOfAnotherSeat(t *testing.T) {
	read := headStatusTestRead()
	read.Binding.UID = read.UID + 1
	report := newHeadStatusReport("0x59", read)
	if report.HeadTier || !report.BindingSeatMismatch {
		t.Fatalf("a binding of another seat reported the head tier: %+v", report)
	}
	if report.Next != "The binding names another fleet seat than the registered one. Publish a manifest of a higher generation with `provider fleet publish`, then run `provider fleet bind`." {
		t.Fatalf("next = %q", report.Next)
	}
	read.Binding.UID = read.UID
	if report := newHeadStatusReport("0x59", read); !report.HeadTier || report.BindingSeatMismatch {
		t.Fatalf("a binding of the registered seat lost the head tier: %+v", report)
	}
}

// A binding of a newer generation than the manifest file points at an out of
// date file, so the report does not call the binding earlier and does not claim
// the head tier.
func TestHeadStatusFlagsABindingNewerThanTheManifest(t *testing.T) {
	read := headStatusTestRead()
	read.ManifestGeneration = read.Binding.Generation - 1
	report := newHeadStatusReport("0x59", read)
	if report.HeadTier || report.BindingStale || !report.BindingNewer {
		t.Fatalf("a newer binding was reported wrongly: %+v", report)
	}
	if !strings.Contains(report.Next, "newer manifest generation") {
		t.Fatalf("next = %q", report.Next)
	}
}

// An environment value that names no endpoint is not the empty value, so it
// does not fall back to the public list.
func TestHeadStatusEndpointsRejectsAnEnvValueWithNoEndpoint(t *testing.T) {
	if got := headStatusEndpoints(nil, " , "); len(got) != 0 {
		t.Fatalf("a value with no endpoint fell back to %v", got)
	}
	if got := headStatusEndpoints(nil, "   "); len(got) != 0 {
		t.Fatalf("a whitespace only value fell back to %v", got)
	}
	if got := headStatusEndpoints(nil, ""); len(got) == 0 {
		t.Fatal("an empty value must keep the public list")
	}
}

// A manifest file older than the chain makes the commitment look out of date as
// well, so the newer binding is named first and the operator is not told to
// publish an older manifest.
func TestHeadStatusNamesANewerBindingBeforeAnOutOfDateCommitment(t *testing.T) {
	read := headStatusTestRead()
	read.ManifestGeneration = read.Binding.Generation - 1
	read.CommitmentCurrent = false
	report := newHeadStatusReport("0x59", read)
	if !strings.Contains(report.Next, "newer manifest generation") {
		t.Fatalf("next = %q", report.Next)
	}
}

// A binding for another manifest generation is not "not yet": waiting for its
// start epoch would not make it count.
func TestHeadStatusDoesNotTellOperatorsToWaitForAStaleBinding(t *testing.T) {
	read := headStatusTestRead()
	read.CurrentEpoch = 5
	read.ManifestGeneration = read.Binding.Generation + 1
	report := newHeadStatusReport("0x59", read)
	if report.BindingState != headBindingStarts || !report.BindingStale {
		t.Fatalf("report = %+v", report)
	}
	if lines := strings.Join(headStatusLines(report), "\n"); strings.Contains(lines, "not yet") {
		t.Fatalf("a stale binding was shown as not yet:\n%s", lines)
	}
}
