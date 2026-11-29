// The grammar and help of `provider fleet storage`, on every platform.
package main

import (
	"strings"
	"testing"

	"github.com/docopt/docopt-go"
)

const fleetStorageTestDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

func fleetStorageTestRequestArgs() []string {
	return []string{"fleet", "storage", "request", "--mount_path=/", "--filesystem_uuid=1234-abcd", "--filesystem_type=ext4", "--former-writers-stopped", "--no-previous-owner-state", "--evidence=a new fleet"}
}

// fleetStorageArgsChooseAFrontCommand names the operator command Run would take
// these arguments for instead of fleet, or "" for fleet. Run dispatches these
// words directly, so the test names them here.
func fleetStorageArgsChooseAFrontCommand(opts docopt.Opts) string {
	for _, name := range []string{"service", "setup", "status", "sn-status", "doctor", "update"} {
		if mustBoolOpt(opts, name) {
			return name
		}
	}
	return ""
}

// Each step takes exactly its file and digest, so nothing can run on bytes the
// operator didn't pin, and the request can't be written without their statements.
func TestFleetStorageCommandGrammar(t *testing.T) {
	for _, args := range [][]string{
		fleetStorageTestRequestArgs(),
		{"fleet", "storage", "plan", "--request=/r.json", "--request-sha256=" + fleetStorageTestDigest},
		{"fleet", "storage", "apply", "--plan=/p.json", "--plan-sha256=" + fleetStorageTestDigest},
	} {
		opts, err := parseArgsForTestErr(args)
		if err != nil {
			t.Fatalf("%v does not parse: %v", args, err)
		}
		if !mustBoolOpt(opts, "fleet") || !mustBoolOpt(opts, "storage") || !mustBoolOpt(opts, args[2]) {
			t.Fatalf("%v did not choose fleet storage %s: %v", args, args[2], opts)
		}
		if got := fleetStorageArgsChooseAFrontCommand(opts); got != "" {
			t.Fatalf("%v chose the front command %q", args, got)
		}
	}
	for _, args := range [][]string{
		{"fleet", "storage"},
		{"fleet", "storage", "plan"},
		{"fleet", "storage", "plan", "--request=/r.json"},
		{"fleet", "storage", "plan", "--request-sha256=" + fleetStorageTestDigest},
		{"fleet", "storage", "apply"},
		{"fleet", "storage", "apply", "--plan=/p.json"},
		{"fleet", "storage", "apply", "--plan-sha256=" + fleetStorageTestDigest},
		{"fleet", "storage", "request"},
		{"fleet", "storage", "request", "--mount_path=/", "--filesystem_uuid=1234-abcd", "--filesystem_type=ext4", "--no-previous-owner-state", "--evidence=a new fleet"},
		{"fleet", "storage", "request", "--mount_path=/", "--filesystem_uuid=1234-abcd", "--filesystem_type=ext4", "--former-writers-stopped", "--evidence=a new fleet"},
		{"fleet", "storage", "request", "--mount_path=/", "--filesystem_uuid=1234-abcd", "--filesystem_type=ext4", "--former-writers-stopped", "--no-previous-owner-state"},
		// Storage is prepared from nothing: no fleet, key or declaration goes in.
		{"fleet", "storage", "plan", "--request=/r.json", "--request-sha256=" + fleetStorageTestDigest, "--durable-volumes=/d.json", "--durable-volumes-sha256=" + fleetStorageTestDigest},
		{"fleet", "storage", "apply", "--plan=/p.json", "--plan-sha256=" + fleetStorageTestDigest, "--hotkey_seed_file=/h.seed"},
		{"fleet", "storage", "plan", "--request=/r.json", "--request-sha256=" + fleetStorageTestDigest, "--manifest=/m.json"},
	} {
		if _, err := parseArgsForTestErr(args); err == nil {
			t.Fatalf("%v parsed", args)
		}
	}
}

// The grammar's own text leads to each step and says what it is for. The
// provider has one usage text, so this reads it rather than a per-command help.
func TestFleetStorageHelp(t *testing.T) {
	usage := mainUsage()
	for _, want := range []string{"provider fleet storage request", "provider fleet storage plan", "provider fleet storage apply", "--filesystem_uuid=<uuid>", "--request-sha256=<hash>", "--plan-sha256=<hash>", "--durable-volumes", "which provider fleet storage prepares", "claim daemons require the daemon-volume schema"} {
		if !strings.Contains(usage, want) {
			t.Errorf("the usage does not show %q", want)
		}
	}
}
