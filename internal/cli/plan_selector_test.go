package cli

import (
	"path/filepath"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

func TestBuildPlanSourceDetails(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")

	source := config.Source{
		ID:        "scdl-source",
		Type:      config.SourceTypeSoundCloud,
		TargetDir: "~/Music",
		URL:       "https://fixture-user:fixture-pass@soundcloud.com/user/likes?utm_source=test#fixture-fragment",
		StateFile: "scdl-source.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "scdl"},
	}
	details := buildPlanSourceDetails(source, config.Defaults{StateDir: stateDir}, 10, engine.PlanWindowFirst, true)

	if details.SourceID != "scdl-source" {
		t.Fatalf("expected source id, got %q", details.SourceID)
	}
	if details.SourceType != "soundcloud" {
		t.Fatalf("expected source type soundcloud, got %q", details.SourceType)
	}
	if details.Adapter != "scdl" {
		t.Fatalf("expected adapter scdl, got %q", details.Adapter)
	}
	if details.URL != "https://soundcloud.com/user/likes" {
		t.Fatalf("expected sanitized url without query, got %q", details.URL)
	}
	if got := (tuiSyncModel{}).planSourceDetailsForSource(source).URL; got != details.URL {
		t.Fatalf("sync TUI URL = %q, want %q", got, details.URL)
	}
	if details.StateFile == "" || filepath.Base(details.StateFile) != "scdl-source.sync.scdl" {
		t.Fatalf("expected resolved state file path, got %q", details.StateFile)
	}
	if details.PlanLimit != 10 || !details.DryRun {
		t.Fatalf("unexpected plan metadata: %+v", details)
	}
}

func TestPlanViewsRedactPrivateSetSecret(t *testing.T) {
	source := config.Source{ID: "set", Type: config.SourceTypeSoundCloud, URL: "https://soundcloud.com/user/sets/name/s-SECRET", Adapter: config.AdapterSpec{Kind: "scdl"}}
	const want = "https://soundcloud.com/user/sets/name/s-REDACTED"
	for name, details := range map[string]planSourceDetails{
		"selector": buildPlanSourceDetails(source, config.Defaults{}, 10, engine.PlanWindowFirst, true),
		"sync TUI": (tuiSyncModel{}).planSourceDetailsForSource(source),
	} {
		if details.URL != want {
			t.Errorf("%s URL = %q, want %q", name, details.URL, want)
		}
	}
}
