package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFleetInitOffline(t *testing.T) {
	dir := t.TempDir()
	seedPath := filepath.Join(dir, "seed")
	if err := os.WriteFile(seedPath, bytes.Repeat([]byte{0x57}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"fleet", "init", "--chain_id=964", "--coordinator=0x" + strings.Repeat("55", 20), "--hotkey=0x" + strings.Repeat("56", 32), "--fleet_id=0x" + strings.Repeat("58", 32), "--client_seed_file=" + seedPath, "--client_id=" + strings.Repeat("01", 16)}
	opts, err := parseArgsForTestErr(args)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var out, info bytes.Buffer
	if err := fleetInit(opts, &out, &info, bytes.NewReader(nil)); err != nil {
		t.Fatalf("init: %v", err)
	}
	path := filepath.Join(dir, "manifest")
	if err := os.WriteFile(path, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	manifest, err := loadFleetManifest(path)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	canonical, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), append(canonical, '\n')) {
		t.Fatal("stdout differs from canonical manifest")
	}
	if !strings.Contains(info.String(), "commitment_sha256:") || !strings.Contains(info.String(), "members: 1") {
		t.Fatal("missing diagnostic output")
	}
	if err := os.Chmod(seedPath, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := fleetInitManifest(opts, bytes.NewReader(nil)); err == nil {
		t.Fatal("accepted public seed file")
	}
}

func TestFleetInitRefusals(t *testing.T) {
	valid := []string{"fleet", "init", "--chain_id=964", "--coordinator=0x" + strings.Repeat("55", 20), "--hotkey=0x" + strings.Repeat("56", 32), "--fleet_id=0x" + strings.Repeat("58", 32)}
	member := "--member=" + strings.Repeat("01", 16) + ":" + strings.Repeat("02", 32)
	cases := [][]string{
		append(append([]string{}, valid...), "--client_id="+strings.Repeat("01", 16)),
		append(append([]string{}, valid...), "--client_seed_file=/nonexistent", "--client_id="+strings.Repeat("01", 16)),
		append(append([]string{}, valid...), member, member),
		append(append([]string{}, valid...), "--member=zz:zz"),
	}
	badHotkey := append([]string{}, valid...)
	badHotkey[4] = "--hotkey=bad"
	cases = append(cases, append(badHotkey, member))
	for i, args := range cases {
		opts, err := parseArgsForTestErr(args)
		if err != nil {
			t.Fatalf("case %d parse: %v", i, err)
		}
		if _, err := fleetInitManifest(opts, bytes.NewReader(nil)); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}
