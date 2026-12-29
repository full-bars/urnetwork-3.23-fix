package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestDohScoreFilesCompatibleAcrossVersions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	u := "https://a.example/dns-query"

	// An older build's score file is a flat map[string]float64 and has no speeds file.
	legacyBytes, err := json.Marshal(map[string]float64{u: 6.0})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, dohScoresFilename), legacyBytes, 0600); err != nil {
		t.Fatal(err)
	}
	scores, err := loadDohScores()
	if err != nil || scores[u] != 6.0 {
		t.Fatalf("legacy score file did not load: scores=%v err=%v", scores, err)
	}
	speeds, err := loadDohSpeeds()
	if err != nil || len(speeds) != 0 {
		t.Fatalf("missing speeds file should load empty: speeds=%v err=%v", speeds, err)
	}

	// A newer build writes both files; the score file stays the old flat map.
	if err := saveDohScores(map[string]float64{u: 3.5}); err != nil {
		t.Fatal(err)
	}
	if err := saveDohSpeeds(map[string]float64{u: 12.5}); err != nil {
		t.Fatal(err)
	}
	rawScores, err := os.ReadFile(filepath.Join(dir, dohScoresFilename))
	if err != nil {
		t.Fatal(err)
	}
	var olderBuildScores map[string]float64
	if err := json.Unmarshal(rawScores, &olderBuildScores); err != nil {
		t.Fatalf("older build cannot parse new score file: %v", err)
	}
	if olderBuildScores[u] != 3.5 {
		t.Fatalf("older build read score %v, want 3.5", olderBuildScores[u])
	}
	scores, err = loadDohScores()
	if err != nil || scores[u] != 3.5 {
		t.Fatalf("new build score file: scores=%v err=%v", scores, err)
	}
	speeds, err = loadDohSpeeds()
	if err != nil || speeds[u] != 12.5 {
		t.Fatalf("new build speeds file: speeds=%v err=%v", speeds, err)
	}
}
