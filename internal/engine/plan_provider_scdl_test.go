package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
)

func testExecutionManifest(t *testing.T, sourceID string, rows []PlanRow, selected []int, order DownloadOrder) ExecutionManifest {
	t.Helper()
	manifest, err := BuildExecutionManifest(sourceID, rows, selected, order)
	if err != nil {
		t.Fatalf("build execution manifest: %v", err)
	}
	return manifest
}

func testSCDLPlanWithTracks(t *testing.T, tracks []soundCloudRemoteTrack, statePayload string) (*scdlSourcePlan, config.Source) {
	t.Helper()
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	source := config.Source{
		ID:        "sc-plan",
		Type:      config.SourceTypeSoundCloud,
		Enabled:   true,
		TargetDir: targetDir,
		URL:       "https://soundcloud.com/user",
		StateFile: "sc-plan.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "scdl"},
	}
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:    stateDir,
			ArchiveFile: "archive.txt",
		},
		Sources: []config.Source{source},
	}
	if err := os.WriteFile(filepath.Join(stateDir, source.StateFile), []byte(statePayload), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, source.ID+".archive.txt"), nil, 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	origEnumerateLimited := enumerateSoundCloudTracksWithLimitFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksWithLimitFn = origEnumerateLimited
	})
	enumerateSoundCloudTracksWithLimitFn = func(ctx context.Context, source config.Source, limit int) ([]soundCloudRemoteTrack, error) {
		return tracks, nil
	}

	provider := NewSCDLPlanProvider()
	plan, err := provider.Build(context.Background(), cfg, source, SyncOptions{Plan: true, PlanLimit: 10})
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	scdlPlan, ok := plan.(*scdlSourcePlan)
	if !ok {
		t.Fatalf("expected *scdlSourcePlan, got %T", plan)
	}
	return scdlPlan, source
}

func TestSCDLPlanProviderBuildClassifiesRowsAndDefaultSelection(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	source := config.Source{
		ID:        "sc-plan",
		Type:      config.SourceTypeSoundCloud,
		Enabled:   true,
		TargetDir: targetDir,
		URL:       "https://soundcloud.com/user",
		StateFile: "sc-plan.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "scdl"},
	}
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:    stateDir,
			ArchiveFile: "archive.txt",
		},
		Sources: []config.Source{source},
	}

	statePath := filepath.Join(stateDir, source.StateFile)
	statePayload := strings.Join([]string{
		"soundcloud track-known known.mp3",
		"soundcloud track-gap missing.mp3",
	}, "\n") + "\n"
	if err := os.WriteFile(statePath, []byte(statePayload), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "known.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write local known file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, source.ID+".archive.txt"), []byte("soundcloud track-known\nsoundcloud track-gap\n"), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	origEnumerateLimited := enumerateSoundCloudTracksWithLimitFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksWithLimitFn = origEnumerateLimited
	})
	gotLimit := -1
	enumerateSoundCloudTracksWithLimitFn = func(ctx context.Context, source config.Source, limit int) ([]soundCloudRemoteTrack, error) {
		gotLimit = limit
		return []soundCloudRemoteTrack{
			{ID: "track-known", Title: "Known"},
			{ID: "track-gap", Title: "Gap"},
			{ID: "track-new", Title: "New"},
		}, nil
	}

	provider := NewSCDLPlanProvider()
	plan, err := provider.Build(context.Background(), cfg, source, SyncOptions{Plan: true, PlanLimit: 10})
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}

	rows := plan.Rows()
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(rows))
	}
	if gotLimit != 0 {
		t.Fatalf("expected complete enumeration (limit=0), got %d", gotLimit)
	}
	if rows[0].Status != PlanRowAlreadyDownloaded || rows[0].Toggleable || rows[0].SelectedByDefault {
		t.Fatalf("unexpected first row classification: %+v", rows[0])
	}
	if rows[1].Status != PlanRowMissingKnownGap || !rows[1].Toggleable || !rows[1].SelectedByDefault {
		t.Fatalf("unexpected second row classification: %+v", rows[1])
	}
	if rows[2].Status != PlanRowMissingNew || !rows[2].Toggleable || !rows[2].SelectedByDefault {
		t.Fatalf("unexpected third row classification: %+v", rows[2])
	}
}

func TestSCDLPlanProviderMatchesSuppliedIDFilename(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "Track [123].mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	source := config.Source{
		ID: "sc-plan-id", Type: config.SourceTypeSoundCloud, Enabled: true,
		TargetDir: targetDir, URL: "https://soundcloud.com/user", StateFile: "tracks.sync.scdl",
		Adapter: config.AdapterSpec{Kind: "scdl"},
	}
	cfg := config.Config{Version: 1, Defaults: config.Defaults{StateDir: stateDir, ArchiveFile: "archive.txt"}, Sources: []config.Source{source}}
	if err := os.WriteFile(filepath.Join(stateDir, source.StateFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, source.ID+".archive.txt"), []byte("soundcloud 123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	original := enumerateSoundCloudTracksWithLimitFn
	t.Cleanup(func() { enumerateSoundCloudTracksWithLimitFn = original })
	enumerateSoundCloudTracksWithLimitFn = func(context.Context, config.Source, int) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{{ID: "123", Title: "Track"}}, nil
	}
	plan, err := (NewSCDLPlanProvider()).BuildWithTracksAndLocalIndex(
		context.Background(), cfg, source, SyncOptions{Plan: true, PlanLimit: 10},
		[]soundCloudRemoteTrack{{ID: "123", Title: "Track"}},
		map[string]int{"track 123": 1},
		[]SoundCloudLocalFile{{Stem: "Track [123]"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	rows := plan.Rows()
	if len(rows) != 1 || rows[0].Status != PlanRowAlreadyDownloaded {
		t.Fatalf("expected cached ID filename to be already downloaded, got %+v", rows)
	}
}

func TestSCDLPlanProviderAppliesSelectionUsesTempSyncAndFiltersSelectedKnownGap(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	source := config.Source{
		ID:        "sc-plan",
		Type:      config.SourceTypeSoundCloud,
		Enabled:   true,
		TargetDir: targetDir,
		URL:       "https://soundcloud.com/user",
		StateFile: "sc-plan.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "scdl"},
	}
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:    stateDir,
			ArchiveFile: "archive.txt",
		},
		Sources: []config.Source{source},
	}

	statePath := filepath.Join(stateDir, source.StateFile)
	statePayload := strings.Join([]string{
		"soundcloud gap-a missing-a.mp3",
		"soundcloud gap-b missing-b.mp3",
	}, "\n") + "\n"
	if err := os.WriteFile(statePath, []byte(statePayload), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	archivePayload := strings.Join([]string{
		"soundcloud gap-a",
		"soundcloud gap-b",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(stateDir, source.ID+".archive.txt"), []byte(archivePayload), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	origEnumerateLimited := enumerateSoundCloudTracksWithLimitFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksWithLimitFn = origEnumerateLimited
	})
	enumerateSoundCloudTracksWithLimitFn = func(ctx context.Context, source config.Source, limit int) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "gap-a", Title: "Gap A"},
			{ID: "gap-b", Title: "Gap B"},
		}, nil
	}

	provider := NewSCDLPlanProvider()
	plan, err := provider.Build(context.Background(), cfg, source, SyncOptions{Plan: true, PlanLimit: 10})
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}

	execPlan, err := plan.ApplySelection(testExecutionManifest(t, source.ID, plan.Rows(), []int{1}, DownloadOrderNewestFirst), PlanApplyOptions{})
	if err != nil {
		t.Fatalf("apply selection: %v", err)
	}
	if got := execPlan.SourceForExec.SelectedPlaylistIDs; len(got) != 1 || got[0] != 1 {
		t.Fatalf("expected selected playlist index [1], got %v", got)
	}
	if execPlan.SourcePreflight == nil || execPlan.SourcePreflight.PlannedDownloadCount != 1 {
		t.Fatalf("expected planned_download_count=1, got %+v", execPlan.SourcePreflight)
	}
	if execPlan.SourceForExec.DisableSyncMode {
		t.Fatalf("did not expect plan subset execution to disable scdl --sync")
	}
	if execPlan.StateSwap.TempSyncPath != "" || execPlan.StateSwap.TempArchivePath != "" {
		t.Fatal("the plan should defer staging to execution")
	}
	if _, repair := execPlan.StateSwap.archiveGapRepairs["gap-a"]; !repair || len(execPlan.StateSwap.archiveGapRepairs) != 1 {
		t.Fatalf("expected only the selected replay ID: %v", execPlan.StateSwap.archiveGapRepairs)
	}
}

func TestSCDLPlanProviderAppliesSelectionOrdersExecutionByDownloadOrder(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	source := config.Source{
		ID:        "sc-plan",
		Type:      config.SourceTypeSoundCloud,
		Enabled:   true,
		TargetDir: targetDir,
		URL:       "https://soundcloud.com/user",
		StateFile: "sc-plan.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "scdl"},
	}
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:    stateDir,
			ArchiveFile: "archive.txt",
		},
		Sources: []config.Source{source},
	}

	if err := os.WriteFile(filepath.Join(stateDir, source.StateFile), []byte(""), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, source.ID+".archive.txt"), []byte(""), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	origEnumerateLimited := enumerateSoundCloudTracksWithLimitFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksWithLimitFn = origEnumerateLimited
	})
	enumerateSoundCloudTracksWithLimitFn = func(ctx context.Context, source config.Source, limit int) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "track-a", Title: "Track A"},
			{ID: "track-b", Title: "Track B"},
			{ID: "track-c", Title: "Track C"},
		}, nil
	}

	provider := NewSCDLPlanProvider()
	plan, err := provider.Build(context.Background(), cfg, source, SyncOptions{Plan: true, PlanLimit: 10})
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}

	execPlan, err := plan.ApplySelection(testExecutionManifest(t, source.ID, plan.Rows(), []int{1, 3}, DownloadOrderOldestFirst), PlanApplyOptions{})
	if err != nil {
		t.Fatalf("apply selection: %v", err)
	}
	if got := execPlan.SourceForExec.SelectedPlaylistIDs; !reflect.DeepEqual(got, []int{3, 1}) {
		t.Fatalf("expected oldest_first selection order [3 1], got %v", got)
	}
	if got := []string{execPlan.PlannedSoundCloudTracks[0].ID, execPlan.PlannedSoundCloudTracks[1].ID}; !reflect.DeepEqual(got, []string{"track-c", "track-a"}) {
		t.Fatalf("expected planned track execution order [track-c track-a], got %v", got)
	}
}

func TestSCDLPlanProviderApplySelectionRejectsManifestSourceMismatch(t *testing.T) {
	plan, source := testSCDLPlanWithTracks(t, []soundCloudRemoteTrack{
		{ID: "track-a", Title: "Track A"},
	}, "")
	manifest := testExecutionManifest(t, source.ID, plan.Rows(), []int{1}, DownloadOrderNewestFirst)
	manifest.SourceID = "other-source"

	if _, err := plan.ApplySelection(manifest, PlanApplyOptions{}); err == nil {
		t.Fatalf("expected source mismatch to be rejected")
	}
}

func TestSCDLPlanProviderApplySelectionRejectsMissingSelectedIndex(t *testing.T) {
	plan, source := testSCDLPlanWithTracks(t, []soundCloudRemoteTrack{
		{ID: "track-a", Title: "Track A"},
	}, "")
	manifest := testExecutionManifest(t, source.ID, plan.Rows(), []int{1}, DownloadOrderNewestFirst)
	manifest.SelectedIndices = []int{99}

	if _, err := plan.ApplySelection(manifest, PlanApplyOptions{}); err == nil {
		t.Fatalf("expected missing selected index to be rejected")
	}
}

func TestSCDLPlanProviderApplySelectionRejectsNonToggleableSelectedIndex(t *testing.T) {
	plan, source := testSCDLPlanWithTracks(t, []soundCloudRemoteTrack{
		{ID: "known-a", Title: "Known A"},
		{ID: "track-b", Title: "Track B"},
	}, "soundcloud known-a Known A.mp3\n")
	manifest := testExecutionManifest(t, source.ID, plan.Rows(), []int{2}, DownloadOrderNewestFirst)
	manifest.SelectedIndices = []int{1}

	if _, err := plan.ApplySelection(manifest, PlanApplyOptions{}); err == nil {
		t.Fatalf("expected non-toggleable selected index to be rejected")
	}
}

func TestSCDLPlanProviderApplySelectionRejectsMalformedExecutionEntry(t *testing.T) {
	plan, source := testSCDLPlanWithTracks(t, []soundCloudRemoteTrack{
		{ID: "track-a", Title: "Track A"},
		{ID: "track-b", Title: "Track B"},
		{ID: "track-c", Title: "Track C"},
	}, "")
	manifest := testExecutionManifest(t, source.ID, plan.Rows(), []int{1, 3}, DownloadOrderOldestFirst)
	manifest.Execution[0].RemoteID = "wrong-track"

	if _, err := plan.ApplySelection(manifest, PlanApplyOptions{}); err == nil {
		t.Fatalf("expected malformed execution entry to be rejected")
	}
}

func TestSCDLPlanProviderEmptySelectionNoOp(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	source := config.Source{
		ID:        "sc-plan",
		Type:      config.SourceTypeSoundCloud,
		Enabled:   true,
		TargetDir: targetDir,
		URL:       "https://soundcloud.com/user",
		StateFile: "sc-plan.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "scdl"},
	}
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:    stateDir,
			ArchiveFile: "archive.txt",
		},
		Sources: []config.Source{source},
	}

	if err := os.WriteFile(filepath.Join(stateDir, source.StateFile), []byte(""), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, source.ID+".archive.txt"), []byte(""), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	origEnumerateLimited := enumerateSoundCloudTracksWithLimitFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksWithLimitFn = origEnumerateLimited
	})
	enumerateSoundCloudTracksWithLimitFn = func(ctx context.Context, source config.Source, limit int) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "track-a", Title: "Track A"},
		}, nil
	}

	provider := NewSCDLPlanProvider()
	plan, err := provider.Build(context.Background(), cfg, source, SyncOptions{Plan: true, PlanLimit: 10})
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}

	execPlan, err := plan.ApplySelection(testExecutionManifest(t, source.ID, plan.Rows(), nil, DownloadOrderNewestFirst), PlanApplyOptions{})
	if err != nil {
		t.Fatalf("apply empty selection: %v", err)
	}
	if execPlan.SourcePreflight == nil || execPlan.SourcePreflight.PlannedDownloadCount != 0 {
		t.Fatalf("expected no-op preflight planned_download_count=0, got %+v", execPlan.SourcePreflight)
	}
	if len(execPlan.SourceForExec.SelectedPlaylistIDs) != 0 {
		t.Fatalf("expected no selected playlist ids, got %v", execPlan.SourceForExec.SelectedPlaylistIDs)
	}
	if execPlan.StateSwap.TempSyncPath != "" || execPlan.StateSwap.TempArchivePath != "" {
		t.Fatalf("expected no temp file rewrites on empty selection, got %+v", execPlan.StateSwap)
	}
}

func TestSCDLPlanProviderAppliesSelectionKeepsSyncForNewTracks(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	source := config.Source{
		ID:        "sc-plan",
		Type:      config.SourceTypeSoundCloud,
		Enabled:   true,
		TargetDir: targetDir,
		URL:       "https://soundcloud.com/user",
		StateFile: "sc-plan.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "scdl"},
	}
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:    stateDir,
			ArchiveFile: "archive.txt",
		},
		Sources: []config.Source{source},
	}

	statePath := filepath.Join(stateDir, source.StateFile)
	if err := os.WriteFile(statePath, []byte("soundcloud known-a known-a.mp3\n"), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, source.ID+".archive.txt"), []byte("soundcloud known-a\n"), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	origEnumerateLimited := enumerateSoundCloudTracksWithLimitFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksWithLimitFn = origEnumerateLimited
	})
	enumerateSoundCloudTracksWithLimitFn = func(ctx context.Context, source config.Source, limit int) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "known-a", Title: "Known A"},
			{ID: "new-a", Title: "New A"},
		}, nil
	}

	provider := NewSCDLPlanProvider()
	plan, err := provider.Build(context.Background(), cfg, source, SyncOptions{Plan: true, PlanLimit: 10})
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}

	execPlan, err := plan.ApplySelection(testExecutionManifest(t, source.ID, plan.Rows(), []int{2}, DownloadOrderNewestFirst), PlanApplyOptions{})
	if err != nil {
		t.Fatalf("apply selection: %v", err)
	}
	if execPlan.SourceForExec.DisableSyncMode {
		t.Fatalf("did not expect plan subset execution to disable scdl --sync for new tracks")
	}
	if execPlan.StateSwap.TempSyncPath != "" || execPlan.StateSwap.TempArchivePath != "" || len(execPlan.StateSwap.archiveGapRepairs) != 0 {
		t.Fatal("the plan should defer staging to execution and retain the archive for new tracks")
	}
}

func TestLimitedSoundCloudPlanUsesCompleteMembershipForRemovals(t *testing.T) {
	for _, incomplete := range []bool{false, true} {
		name := "complete"
		if incomplete {
			name = "incomplete"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			source := config.Source{ID: "likes", TargetDir: dir, Type: config.SourceTypeSoundCloud,
				URL: "https://soundcloud.com/example/likes", StateFile: "likes.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
			cfg := config.Config{Defaults: config.Defaults{StateDir: dir, ArchiveFile: "archive.txt"}}
			for file, data := range map[string]string{
				source.StateFile:     "soundcloud 900 outside-window.mp3\nsoundcloud 901 departed.mp3\n",
				"outside-window.mp3": "still present",
				"departed.mp3":       "departed",
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			enumerate := enumerateSoundCloudTracksWithLimitFn
			t.Cleanup(func() { enumerateSoundCloudTracksWithLimitFn = enumerate })
			enumerateSoundCloudTracksWithLimitFn = func(ctx context.Context, _ config.Source, limit int) ([]soundCloudRemoteTrack, error) {
				if limit != 0 || !requireCompleteSoundCloudList(ctx) {
					t.Fatal("departure check used an unverified lookup")
				}
				tracks := []soundCloudRemoteTrack{{ID: "101"}, {ID: "102"}, {ID: "900"}}
				if incomplete {
					return tracks, errIncompleteSoundCloudList
				}
				return tracks, nil
			}
			plan, err := NewSCDLPlanProvider().Build(context.Background(), cfg, source, SyncOptions{Plan: true, PlanLimit: 2})
			if err != nil || len(plan.Rows()) != 2 {
				t.Fatalf("expected two rows, got %v, %v", plan, err)
			}
			execution, err := plan.ApplySelection(testExecutionManifest(t, source.ID, plan.Rows(), nil, DownloadOrderNewestFirst), PlanApplyOptions{})
			if err != nil {
				t.Fatal(err)
			}
			swap := execution.StateSwap
			if swap.CanRemoveDeparted == incomplete {
				t.Fatalf("invalid departure check for %s lookup", name)
			}
			if incomplete {
				return
			}
			var outcome sourceRunOutcome
			if err := NewSyncer(nil, nil, nil).removeDepartedSoundCloud(context.Background(), source, swap, SyncOptions{}, &outcome); err != nil {
				t.Fatal(err)
			}
			if len(outcome.KeptSongs) != 1 || filepath.Base(outcome.KeptSongs[0].Path) != "departed.mp3" {
				t.Fatalf("expected only the departure to reach confirmation: %+v", outcome.KeptSongs)
			}
		})
	}
}
