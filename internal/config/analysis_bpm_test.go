package config

import (
	"strings"
	"testing"
)

const analysisBase = `version: 1
sources:
  - id: sample
    type: spotify
    target_dir: /tmp/music
    url: https://open.spotify.com/playlist/sample
    adapter:
      kind: deemix
`

func TestAnalysisBPMRangeDefaults(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no rekordbox block": {},
		"empty analysis":     {Rekordbox: &RekordboxConfig{}},
	} {
		min, max := cfg.AnalysisBPMRange()
		if min != 108 || max != 215 {
			t.Fatalf("%s: got %g-%g, want 108-215", name, min, max)
		}
	}
	min, max := Config{Rekordbox: &RekordboxConfig{Analysis: RekordboxAnalysisConfig{BPMMax: bpmPtr(180)}}}.AnalysisBPMRange()
	if min != 108 || max != 180 {
		t.Fatalf("partial override: got %g-%g", min, max)
	}
}

func TestAnalysisBPMRangeLoadsAndSurvivesCanonicalSave(t *testing.T) {
	payload := analysisBase + "rekordbox:\n  analysis:\n    bpm_min: 70\n    bpm_max: 180.5\n"
	cfg, err := ParseSingleFile("config.yaml", []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if min, max := cfg.AnalysisBPMRange(); min != 70 || max != 180.5 {
		t.Fatalf("loaded %g-%g", min, max)
	}
	saved, err := MarshalCanonical(cfg)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := ParseSingleFile("config.yaml", saved)
	if err != nil {
		t.Fatal(err)
	}
	if min, max := reloaded.AnalysisBPMRange(); min != 70 || max != 180.5 {
		t.Fatalf("reloaded %g-%g from:\n%s", min, max, saved)
	}

	plain, err := ParseSingleFile("config.yaml", []byte(analysisBase+"rekordbox:\n  backup_dir: /tmp/b\n"))
	if err != nil {
		t.Fatal(err)
	}
	saved, err = MarshalCanonical(plain)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "analysis:") {
		t.Fatalf("unset analysis block was written:\n%s", saved)
	}
}

func TestValidateAnalysisBPMRange(t *testing.T) {
	for _, tc := range []struct {
		block string
		ok    bool
	}{
		{"", true},
		{"    bpm_min: 70\n    bpm_max: 180\n", true},
		{"    bpm_min: 40\n    bpm_max: 300\n", true},
		{"    bpm_min: 180\n    bpm_max: 180\n", false},
		{"    bpm_min: 200\n", true},
		{"    bpm_min: 220\n", false},
		{"    bpm_max: 100\n", false},
		{"    bpm_min: 39\n", false},
		{"    bpm_max: 301\n", false},
		{"    bpm_min: -5\n", false},
		{"    bpm_min: .nan\n", false},
		{"    bpm_min: 0\n", false},
		{"    bpm_max: 0\n", false},
	} {
		cfg, err := ParseSingleFile("config.yaml", []byte(analysisBase+"rekordbox:\n  analysis:\n"+tc.block))
		if err != nil {
			t.Fatalf("%q: parse: %v", tc.block, err)
		}
		err = Validate(cfg)
		hasRange := err != nil && strings.Contains(err.Error(), "rekordbox.analysis BPM range")
		if tc.ok == hasRange {
			t.Fatalf("%q: ok=%t, got %v", tc.block, tc.ok, err)
		}
	}
}

func bpmPtr(v float64) *float64 { return &v }
