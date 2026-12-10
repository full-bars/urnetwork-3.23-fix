package main

import "testing"

// TestVersionDefault verifies that Version defaults to "dev" when built
// without release.yml's -X main.Version=... ldflag.
func TestVersionDefault(t *testing.T) {
	if Version == "" {
		t.Fatal("Version must not be empty")
	}
	if Version != "dev" {
		t.Errorf("Version = %q, want %q", Version, "dev")
	}
}

// TestArgsForInvocation verifies that urtop and urlogs links dispatch to
// top and logs while preserving any trailing arguments.
func TestArgsForInvocation(t *testing.T) {
	cases := []struct {
		argv0 string
		args  []string
		want  []string
	}{
		{"urnet-docker", []string{"status"}, []string{"status"}},
		{"/usr/local/bin/urnet-docker", nil, []string{}},
		{"urtop", nil, []string{"top"}},
		{"urlogs", []string{"--unit", "urfix", "100"}, []string{"logs", "--unit", "urfix", "100"}},
		{`C:\tools\urlogs.exe`, []string{"--help"}, []string{"logs", "--help"}},
		{"/usr/local/bin/urtop", []string{"--unit", "urfix"}, []string{"top", "--unit", "urfix"}},
		{`C:\tools\urtop.exe`, []string{"--interval", "2s"}, []string{"top", "--interval", "2s"}},
		{"URTOP.EXE", nil, []string{"top"}},
		{"URLOGS.EXE", nil, []string{"logs"}},
		{"./urtop", []string{"top"}, []string{"top", "top"}},
		{"urtopper", nil, []string{}},
		{"", []string{"logs"}, []string{"logs"}},
	}
	for _, c := range cases {
		got := argsForInvocation(c.argv0, c.args)
		if len(got) != len(c.want) {
			t.Errorf("%q %v: got %v want %v", c.argv0, c.args, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%q %v: got %v want %v", c.argv0, c.args, got, c.want)
				break
			}
		}
	}
}
