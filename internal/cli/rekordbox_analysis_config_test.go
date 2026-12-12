package cli

import (
	"testing"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/rekordbox/syncconfig"
)

func TestRekordboxSyncDefaultsKeepAnalysisRange(t *testing.T) {
	base := config.Config{Rekordbox: &config.RekordboxConfig{Analysis: config.RekordboxAnalysisConfig{BPMMin: bpmPtr(70), BPMMax: bpmPtr(180)}}}
	var rb syncconfig.Config
	rb.Defaults.DBDir = "/tmp/rb"
	merged := configWithRekordboxSyncDefaults(base, rb)
	if merged.Rekordbox.DBDir != "/tmp/rb" {
		t.Fatalf("db dir %q", merged.Rekordbox.DBDir)
	}
	if min, max := merged.AnalysisBPMRange(); min != 70 || max != 180 {
		t.Fatalf("analysis range lost: %g-%g", min, max)
	}
	if min, max := configWithRekordboxSyncDefaults(config.Config{}, rb).AnalysisBPMRange(); min != 108 || max != 215 {
		t.Fatalf("default range %g-%g", min, max)
	}
}

func bpmPtr(v float64) *float64 { return &v }
