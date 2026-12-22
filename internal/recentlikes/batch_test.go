package recentlikes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
)

func TestRecentBatchPublishAndRetry(t *testing.T) {
	env := newBatchTestEnv(t)
	audio := generateTestAudio(t, ".mp3", "3")
	f := newSCDLFixture(t, `
for arg do
    case "$arg" in https://api.soundcloud.com/tracks/*) id=${arg##*/} ;; esac
done
[ -n "$id" ] || exit 2
echo "$id" >> "$dir/batch-order"
if [ "$id" = 907 ] && [ ! -f "$dir/retry" ]; then exit 1; fi
cp "$dir/audio" "$id.mp3"
done_with "$id" "$id.mp3"
`, audio)
	writeFileMode(t, filepath.Join(fakeDir, "batch-order"), "", 0o600)
	f.cfg = env.cfg
	f.cfg.PriorHoldingDir = env.priorDir
	f.likes[0].Track.Policy = "MONETIZE" // A full stream alongside ALLOW tracks.
	prior := makeTrack(910, "Prior", 3000)
	sum := seedCompletedHolding(t, env.priorDir, prior, testBatchRevision, transferSCDL, ".mp3", audio)
	f.likes = append([]like{{Kind: "like", Track: &prior}}, f.likes...)
	f.retime()

	ctx := context.Background()
	discover := func(want string) string {
		t.Helper()
		out, events, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
		if code != 0 {
			t.Fatalf("discover: %s", events)
		}
		rows, rev := parseListing(t, out)
		if got := statuses(rows); got != want {
			t.Fatalf("rows = %q, want %q", got, want)
		}
		return rev
	}
	publish := func(input string, want string) []saved {
		t.Helper()
		out, events, code := f.run(ctx, input, "publish", "soundcloud-likes", "--selection-stdin", "--recent-batch")
		if want == "" {
			if code == 0 || out != "" {
				t.Fatalf("expected refusal, got %d %s", code, out)
			}
			return nil
		}
		var res result
		if code != 0 || json.Unmarshal([]byte(out), &res) != nil {
			t.Fatalf("publish: %d %s %s", code, out, events)
		}
		var got []string
		for _, tr := range res.Tracks {
			got = append(got, tr.ID+":"+tr.Outcome+":"+tr.Publication)
		}
		if strings.Join(got, " ") != want {
			t.Fatalf("results = %s, want %s\n%s", out, want, events)
		}
		return res.Tracks
	}
	rev := discover("910:new 909:new 907:new 906:long")
	publish(selection(rev, "906"), "")
	tracks := publish(fmt.Sprintf(`{"revision":%q,"ids":["909","907","910"]}`, rev),
		"910:new:published 909:new:published 907:failed:unpublished")
	if tracks[0].SHA256 != sum || fakeOutput(t, "batch-order") != "907\n909\n" {
		t.Fatalf("prior digest = %s, scdl order = %q", tracks[0].SHA256, fakeOutput(t, "batch-order"))
	}
	retry := discover("907:new 906:long")
	publish(selection(rev, "907"), "")
	writeFileMode(t, filepath.Join(fakeDir, "retry"), "", 0o600)
	t.Cleanup(func() { _ = os.Remove(filepath.Join(fakeDir, "retry")) })
	publish(selection(retry, "907"), "907:new:published")
	discover("906:long")
	if got := fakeOutput(t, "batch-order"); got != "907\n909\n907\n" {
		t.Fatalf("scdl order = %q", got)
	}

	state := "# existing header\n\nsoundcloud 908 Known.mp3\nsoundcloud 700\n" +
		"soundcloud 909 " + filepath.Join(env.libRoot, "Newest [909].mp3") + "\n" +
		"soundcloud 910 " + filepath.Join(env.libRoot, "Prior [910].mp3") + "\n" +
		"soundcloud 907 " + filepath.Join(env.libRoot, "Tone [907].mp3") + "\n"
	for path, want := range map[string]string{
		env.stateFile:   state,
		env.archiveFile: "soundcloud 908\nsoundcloud 909\nsoundcloud 910\nsoundcloud 907\n",
	} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want %q", path, got, err, want)
		}
	}
}

func newBatchCLIFixture(t *testing.T, audio []byte) (*batchTestEnv, *fixture) {
	t.Helper()
	env := newBatchTestEnv(t)
	f := newSCDLFixture(t, `
for arg do
    case "$arg" in https://api.soundcloud.com/tracks/*) id=${arg##*/} ;; esac
done
[ -n "$id" ] || exit 2
echo "$id" >> "$dir/batch-order"
cp "$dir/audio" "$id.mp3"
done_with "$id" "$id.mp3"
`, audio)
	writeFileMode(t, filepath.Join(fakeDir, "batch-order"), "", 0o600)
	f.cfg = env.cfg
	return env, f
}

func TestRecentBatchRecoveryDiscoverAndPublishFlow(t *testing.T) {
	audio := generateTestAudio(t, ".mp3", "3")
	env, f := newBatchCLIFixture(t, audio)
	ctx := context.Background()

	// Normal discovery finds both eligible tracks.
	out, events, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
	if code != 0 {
		t.Fatalf("initial discover: %d %s", code, events)
	}
	rows, origRev := parseListing(t, out)
	if got := statuses(rows); got != "909:new 907:new 906:long" {
		t.Fatalf("initial rows = %q", got)
	}

	// Simulate crash mid-commit of 907 (first track oldest-first) after .scdl append, before archive append.
	injected := errors.New("crash after scdl append")
	commitCrashHook = func(step string) error {
		if step == "after_state_append" {
			return injected
		}
		return nil
	}
	t.Cleanup(func() { commitCrashHook = nil })
	pubOut, _, pubCode := f.run(ctx, fmt.Sprintf(`{"revision":%q,"ids":["909","907"]}`, origRev),
		"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch")
	if pubCode == 0 || pubOut != "" {
		t.Fatalf("expected crash failure, got %d %s", pubCode, pubOut)
	}
	commitCrashHook = nil

	// Reset telemetry and snapshot live files before testing recovery flow.
	f.requests = nil
	writeFileMode(t, filepath.Join(fakeDir, "batch-order"), "", 0o600)
	snap := env.liveSnapshot()

	// Recovery discover MUST be read-only, make zero network calls, and offer ONLY 907 at position 1.
	recOut1, recErr1, recCode1 := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
	if recCode1 != 0 {
		t.Fatalf("recovery discover: %d %s", recCode1, recErr1)
	}
	if len(f.requests) != 0 {
		t.Fatalf("recovery discover made network requests: %v", f.requests)
	}
	if env.liveSnapshot() != snap {
		t.Fatal("recovery discover modified live files")
	}
	recRows, recRev := parseListing(t, recOut1)
	if len(recRows) != 1 {
		t.Fatalf("recovery rows = %+v, want 1 row", recRows)
	}
	if recRows[0].ID != "907" || recRows[0].Position != 1 || recRows[0].Status != "new" ||
		recRows[0].Title != recoveryTitlePrefix+"Tone" || recRows[0].Artist != "Example Artist" || recRows[0].Duration != 3000 {
		t.Fatalf("unexpected recovery row: %+v", recRows[0])
	}
	if recRev == origRev || !revisionPattern.MatchString(recRev) {
		t.Fatalf("recovery revision = %q, orig = %q", recRev, origRev)
	}

	// Second recovery discover MUST return the exact same stable revision, still read-only and offline.
	recOut2, recErr2, recCode2 := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
	if recCode2 != 0 {
		t.Fatalf("second recovery discover: %d %s", recCode2, recErr2)
	}
	_, recRev2 := parseListing(t, recOut2)
	if recRev2 != recRev || len(f.requests) != 0 {
		t.Fatalf("recovery revision unstable (%q vs %q) or network used (%v)", recRev2, recRev, f.requests)
	}

	// Unrelated approval (track B=909), stale original revision, wrong ID, or extra IDs MUST all fail closed.
	for name, input := range map[string]string{
		"unrelated track B with stale rev": selection(origRev, "909"),
		"stale original rev with 907":      selection(origRev, "907"),
		"stale original rev with both":     fmt.Sprintf(`{"revision":%q,"ids":["909","907"]}`, origRev),
		"recovery rev with wrong id":       selection(recRev, "909"),
		"recovery rev with extra id":       fmt.Sprintf(`{"revision":%q,"ids":["907","909"]}`, recRev),
	} {
		out, _, code := f.run(ctx, input, "publish", "soundcloud-likes", "--selection-stdin", "--recent-batch")
		if code == 0 || out != "" {
			t.Fatalf("%s unexpectedly succeeded: %d %s", name, code, out)
		}
		if len(f.requests) != 0 || fakeOutput(t, "batch-order") != "" || env.liveSnapshot() != snap {
			t.Fatalf("%s caused side effects (net=%v scdl=%q)", name, f.requests, fakeOutput(t, "batch-order"))
		}
	}

	// Exact recovery revision + exact single ID finishes ONLY 907 with zero network and zero scdl runs.
	doneOut, doneEvents, doneCode := f.run(ctx, selection(recRev, "907"),
		"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch")
	if doneCode != 0 {
		t.Fatalf("recovery publish failed: %d %s", doneCode, doneEvents)
	}
	if len(f.requests) != 0 {
		t.Fatalf("recovery publish made network requests: %v", f.requests)
	}
	if got := fakeOutput(t, "batch-order"); got != "" {
		t.Fatalf("recovery publish invoked scdl: %q", got)
	}
	var res result
	if err := json.Unmarshal([]byte(doneOut), &res); err != nil {
		t.Fatalf("parse recovery result: %v %s", err, doneOut)
	}
	if res.Source != engine.LikesSourceID || len(res.Tracks) != 1 ||
		res.Tracks[0].ID != "907" || res.Tracks[0].Position != 1 ||
		res.Tracks[0].Title != "Tone" || res.Tracks[0].Artist != "Example Artist" ||
		res.Tracks[0].Outcome != "new" || res.Tracks[0].Publication != "published" ||
		res.Tracks[0].Playback != "unavailable" || !revisionPattern.MatchString(res.Tracks[0].SHA256) {
		t.Fatalf("unexpected recovery result: %+v", res)
	}
	if !strings.Contains(doneEvents, `"phase":"starting"`) || !strings.Contains(doneEvents, `"committed":`) {
		t.Fatalf("unexpected recovery progress events: %s", doneEvents)
	}

	// Only 907 was committed; 909 was untouched.
	wantState := "# existing header\n\nsoundcloud 908 Known.mp3\nsoundcloud 700\n" +
		"soundcloud 907 " + filepath.Join(env.libRoot, "Tone [907].mp3") + "\n"
	if got, _ := os.ReadFile(env.stateFile); string(got) != wantState {
		t.Fatalf("state = %q, want %q", got, wantState)
	}
	if got, _ := os.ReadFile(env.archiveFile); string(got) != "soundcloud 908\nsoundcloud 907\n" {
		t.Fatalf("archive = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(env.libRoot, "Newest [909].mp3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unrelated track 909 was published during recovery: %v", err)
	}

	// Replaying the recovery revision after completion MUST fail closed.
	if replayOut, _, replayCode := f.run(ctx, selection(recRev, "907"),
		"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch"); replayCode == 0 || replayOut != "" {
		t.Fatalf("replayed recovery publish succeeded: %d %s", replayCode, replayOut)
	}

	// Normal discovery resumes cleanly with 907 now saved and 909 still available.
	afterOut, afterErr, afterCode := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
	if afterCode != 0 {
		t.Fatalf("post-recovery discover: %d %s", afterCode, afterErr)
	}
	afterRows, _ := parseListing(t, afterOut)
	if got := statuses(afterRows); got != "909:new 906:long" {
		t.Fatalf("post-recovery rows = %q", got)
	}
}

func TestRecentBatchPendingTempDebrisCLI(t *testing.T) {
	audio := generateTestAudio(t, ".mp3", "3")
	ctx := context.Background()

	t.Run("harmless_debris_read_only_discover_then_confirmed_cleanup", func(t *testing.T) {
		env, f := newBatchCLIFixture(t, audio)
		batchDir := filepath.Join(env.holdingDir, batchDirName)
		if err := os.Mkdir(batchDir, 0o700); err != nil {
			t.Fatal(err)
		}
		tmpPath := filepath.Join(batchDir, pendingTempName)
		writeFileMode(t, tmpPath, "{partial", 0o600)

		out, errOut, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
		if code != 0 {
			t.Fatalf("discover with pending.tmp failed: %d %s", code, errOut)
		}
		if _, err := os.Lstat(tmpPath); err != nil {
			t.Fatalf("discover modified holdingDir by removing pending.tmp: %v", err)
		}
		_, rev := parseListing(t, out)

		// Stale publish must NOT clean pending.tmp.
		if _, _, badCode := f.run(ctx, selection(testBatchRevision, "907"),
			"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch"); badCode == 0 {
			t.Fatal("stale publish succeeded")
		}
		if _, err := os.Lstat(tmpPath); err != nil {
			t.Fatalf("stale publish removed pending.tmp: %v", err)
		}

		// Valid confirmed publish cleans pending.tmp and succeeds.
		pubOut, pubErr, pubCode := f.run(ctx, selection(rev, "907"),
			"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch")
		if pubCode != 0 || !strings.Contains(pubOut, `"soundcloudId":"907"`) {
			t.Fatalf("confirmed publish with pending.tmp: %d %s %s", pubCode, pubOut, pubErr)
		}
		if _, err := os.Lstat(tmpPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pending.tmp still exists after confirmed publish: %v", err)
		}
	})

	t.Run("hostile_pending_tmp_fails_closed", func(t *testing.T) {
		env, f := newBatchCLIFixture(t, audio)
		batchDir := filepath.Join(env.holdingDir, batchDirName)
		if err := os.Mkdir(batchDir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(env.root, "outside")
		writeFileMode(t, target, "keep", 0o600)
		if err := os.Symlink(target, filepath.Join(batchDir, pendingTempName)); err != nil {
			t.Fatal(err)
		}
		if out, _, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch"); code == 0 || out != "" {
			t.Fatalf("discover accepted symlinked pending.tmp: %d %s", code, out)
		}
		if _, err := os.Lstat(target); err != nil {
			t.Fatalf("target touched: %v", err)
		}
	})
}

func TestRecentBatchReuseValidatedHoldingWithoutNewTransfer(t *testing.T) {
	audio := generateTestAudio(t, ".mp3", "3")
	ctx := context.Background()
	tr907 := makeTrack(907, "Tone", 3000)

	t.Run("reuse_after_receipt_before_intent", func(t *testing.T) {
		env, f := newBatchCLIFixture(t, audio)
		wantSum := seedCompletedHolding(t, env.transferDir("907"), tr907, testBatchRevision, transferSCDL, ".mp3", audio)

		out, errOut, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
		if code != 0 {
			t.Fatalf("discover: %d %s", code, errOut)
		}
		rows, rev := parseListing(t, out)
		if got := statuses(rows); got != "909:new 907:new 906:long" {
			t.Fatalf("rows = %q, want 907 reusable as new", got)
		}

		pubOut, pubErr, pubCode := f.run(ctx, selection(rev, "907"),
			"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch")
		if pubCode != 0 {
			t.Fatalf("publish reusing holding failed: %d %s", pubCode, pubErr)
		}
		if got := fakeOutput(t, "batch-order"); got != "" {
			t.Fatalf("expected zero scdl transfers on reuse, got %q", got)
		}
		var res result
		if err := json.Unmarshal([]byte(pubOut), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Tracks) != 1 || res.Tracks[0].ID != "907" || res.Tracks[0].Outcome != "new" ||
			res.Tracks[0].Publication != "published" || res.Tracks[0].SHA256 != wantSum {
			t.Fatalf("unexpected reuse result: %+v", res)
		}
		if _, err := os.Stat(filepath.Join(env.libRoot, "Tone [907].mp3")); err != nil {
			t.Fatalf("published file missing: %v", err)
		}
	})

	t.Run("incomplete_claims_stay_blocked", func(t *testing.T) {
		for name, setup := range map[string]func(*batchTestEnv){
			"claim only": func(e *batchTestEnv) {
				d := e.transferDir("907")
				seedCompletedHolding(t, d, tr907, testBatchRevision, transferSCDL, ".mp3", audio)
				_ = os.Remove(filepath.Join(d, receiptName))
				_ = os.Remove(filepath.Join(d, "soundcloud-907.mp3"))
			},
			"audio without receipt": func(e *batchTestEnv) {
				d := e.transferDir("907")
				seedCompletedHolding(t, d, tr907, testBatchRevision, transferSCDL, ".mp3", audio)
				_ = os.Remove(filepath.Join(d, receiptName))
			},
			"claim with scratch": func(e *batchTestEnv) {
				d := e.transferDir("907")
				seedCompletedHolding(t, d, tr907, testBatchRevision, transferSCDL, ".mp3", audio)
				_ = os.Remove(filepath.Join(d, receiptName))
				_ = os.Remove(filepath.Join(d, "soundcloud-907.mp3"))
				_ = os.Mkdir(filepath.Join(d, scratchName), 0o700)
			},
		} {
			t.Run(name, func(t *testing.T) {
				env, f := newBatchCLIFixture(t, audio)
				setup(env)
				out, errOut, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
				if code != 0 {
					t.Fatalf("discover: %d %s", code, errOut)
				}
				rows, rev := parseListing(t, out)
				if got := statuses(rows); got != "909:new 907:unknown 906:long" {
					t.Fatalf("rows = %q, want 907 blocked as unknown", got)
				}
				if pubOut, _, pubCode := f.run(ctx, selection(rev, "907"),
					"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch"); pubCode == 0 || pubOut != "" {
					t.Fatalf("publish accepted incomplete claim %q: %d %s", name, pubCode, pubOut)
				}
				if got := fakeOutput(t, "batch-order"); got != "" {
					t.Fatalf("incomplete claim %q ran scdl: %q", name, got)
				}
			})
		}
	})

	t.Run("tampered_holding_refused", func(t *testing.T) {
		for name, tamper := range map[string]func(*batchTestEnv){
			"altered audio bytes": func(e *batchTestEnv) {
				p := filepath.Join(e.transferDir("907"), "soundcloud-907.mp3")
				data, _ := os.ReadFile(p)
				data[len(data)-1] ^= 0xff
				_ = os.WriteFile(p, data, 0o600)
			},
			"corrupt audio with matching receipt": func(e *batchTestEnv) {
				seedCompletedHolding(t, e.transferDir("907"), tr907, testBatchRevision, transferSCDL, ".mp3", []byte("not-audio-bytes"))
			},
			"symlinked audio": func(e *batchTestEnv) {
				realFile := filepath.Join(e.root, "ext.mp3")
				_ = os.WriteFile(realFile, audio, 0o600)
				p := filepath.Join(e.transferDir("907"), "soundcloud-907.mp3")
				_ = os.Remove(p)
				_ = os.Symlink(realFile, p)
			},
		} {
			t.Run("before_discover_"+name, func(t *testing.T) {
				env, f := newBatchCLIFixture(t, audio)
				seedCompletedHolding(t, env.transferDir("907"), tr907, testBatchRevision, transferSCDL, ".mp3", audio)
				tamper(env)
				out, errOut, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
				if code != 0 {
					t.Fatalf("discover: %d %s", code, errOut)
				}
				rows, rev := parseListing(t, out)
				if got := statuses(rows); got != "909:new 907:unknown 906:long" {
					t.Fatalf("rows = %q, want tampered 907 unknown", got)
				}
				if pubOut, _, pubCode := f.run(ctx, selection(rev, "907"),
					"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch"); pubCode == 0 || pubOut != "" {
					t.Fatalf("publish accepted tampered holding %q", name)
				}
				if got := fakeOutput(t, "batch-order"); got != "" {
					t.Fatalf("tampered holding %q ran scdl: %q", name, got)
				}
			})
		}

		t.Run("tampered_between_discover_and_publish", func(t *testing.T) {
			env, f := newBatchCLIFixture(t, audio)
			seedCompletedHolding(t, env.transferDir("907"), tr907, testBatchRevision, transferSCDL, ".mp3", audio)
			out, errOut, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
			if code != 0 {
				t.Fatalf("discover: %d %s", code, errOut)
			}
			_, rev := parseListing(t, out)

			// Tamper with the validated audio after discovery approved it.
			p := filepath.Join(env.transferDir("907"), "soundcloud-907.mp3")
			data, _ := os.ReadFile(p)
			data[len(data)-1] ^= 0xff
			_ = os.WriteFile(p, data, 0o600)

			snap := env.liveSnapshot()
			if pubOut, _, pubCode := f.run(ctx, selection(rev, "907"),
				"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch"); pubCode == 0 || pubOut != "" {
				t.Fatalf("publish accepted post-discover tampered holding: %d %s", pubCode, pubOut)
			}
			if got := fakeOutput(t, "batch-order"); got != "" || env.liveSnapshot() != snap {
				t.Fatalf("post-discover tampering caused scdl (%q) or live changes", got)
			}
		})
	})
}

func TestRecentBatchRefusesVerifiedRecordPathLeavingSingleUntouched(t *testing.T) {
	audio := generateTestAudio(t, ".mp3", "3")
	ctx := context.Background()

	t.Run("batch_verifiedRecord_true_refused_before_network", func(t *testing.T) {
		_, f := newBatchCLIFixture(t, audio)
		yes := true
		f.cfg.History.VerifiedRecord = &yes
		if out, _, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch"); code != exitcode.InvalidConfig || out != "" {
			t.Fatalf("discover with verifiedRecord=true: code=%d out=%q", code, out)
		}
		if out, _, code := f.run(ctx, selection(testBatchRevision, "907"),
			"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch"); code != exitcode.InvalidConfig || out != "" {
			t.Fatalf("publish with verifiedRecord=true: code=%d out=%q", code, out)
		}
		if len(f.requests) != 0 || fakeOutput(t, "batch-order") != "" {
			t.Fatalf("verifiedRecord=true ran network (%v) or scdl (%q)", f.requests, fakeOutput(t, "batch-order"))
		}
	})

	for name, plant := range map[string]func(*batchTestEnv){
		"regular file": func(e *batchTestEnv) {
			rec := `{"url":"` + profile + `/likes","library":"` + e.libRoot + `","order":[],"files":{}}`
			writeFileMode(t, e.stateFile+".verified.json", rec, 0o600)
		},
		"symlink to file": func(e *batchTestEnv) {
			real := filepath.Join(e.root, "real.verified.json")
			rec := `{"url":"` + profile + `/likes","library":"` + e.libRoot + `","order":[],"files":{}}`
			writeFileMode(t, real, rec, 0o600)
			if err := os.Symlink(real, e.stateFile+".verified.json"); err != nil {
				t.Fatal(err)
			}
		},
		"dangling symlink": func(e *batchTestEnv) {
			if err := os.Symlink(filepath.Join(e.root, "missing.verified.json"), e.stateFile+".verified.json"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run("batch_paired_verified_"+name, func(t *testing.T) {
			env, f := newBatchCLIFixture(t, audio)
			plant(env)
			if out, _, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch"); code == 0 || out != "" {
				t.Fatalf("discover accepted paired verified %q: %d %s", name, code, out)
			}
			if out, _, code := f.run(ctx, selection(testBatchRevision, "907"),
				"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch"); code == 0 || out != "" {
				t.Fatalf("publish accepted paired verified %q: %d %s", name, code, out)
			}
			if len(f.requests) != 0 || fakeOutput(t, "batch-order") != "" {
				t.Fatalf("paired verified %q ran network (%v) or scdl (%q)", name, f.requests, fakeOutput(t, "batch-order"))
			}
		})

		t.Run("batch_refuses_recovery_when_paired_verified_"+name, func(t *testing.T) {
			env, f := newBatchCLIFixture(t, audio)
			tr907 := makeTrack(907, "Tone", 3000)
			wantSum := seedCompletedHolding(t, env.transferDir("907"), tr907, testBatchRevision, transferSCDL, ".mp3", audio)
			selRef := prepareBatchForTracks(t, env.cfg, testBatchRevision, tr907)
			commitCrashHook = func(step string) error {
				if step == "after_publish_file" {
					return errors.New("stop")
				}
				return nil
			}
			_, _ = batchCommit(ctx, env.cfg, selRef, tr907, env.transferDir("907"), wantSum)
			commitCrashHook = nil

			recOut, recErr, recCode := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
			if recCode != 0 {
				t.Fatalf("pre-verified recovery discover: %d %s", recCode, recErr)
			}
			_, recRev := parseListing(t, recOut)

			// Plant paired .verified.json path before recovery runs.
			plant(env)
			f.requests = nil
			snap := env.liveSnapshot()

			if out, _, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch"); code == 0 || out != "" {
				t.Fatalf("recovery discover accepted paired verified %q", name)
			}
			if out, _, code := f.run(ctx, selection(recRev, "907"),
				"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch"); code == 0 || out != "" {
				t.Fatalf("recovery publish accepted paired verified %q", name)
			}
			if len(f.requests) != 0 || env.liveSnapshot() != snap {
				t.Fatalf("recovery modified live files or used network with paired verified %q", name)
			}
		})
	}

	t.Run("single_mode_verifiedRecord_untouched", func(t *testing.T) {
		f := newFixture(t)
		yes := true
		f.cfg.History.VerifiedRecord = &yes
		rec := `{"url":"` + profile + `/likes","library":"` + f.cfg.History.LibraryRoots[0] + `","order":["908"],"files":{"908":{"path":"Known.mp3","sha256":"` + testBatchRevision + `","size":1}}}`
		f.write("state/likes.scdl.verified.json", rec)
		rows, rev := f.discover()
		if got := statuses(rows); got != "909:unknown 907:new 906:long" {
			t.Fatalf("single discover rows = %q", got)
		}
		f.audio = generateTestAudio(t, ".wav", "3")
		out, errOut, code := f.publish(rev, "907")
		if code != 0 || !strings.Contains(out, `"soundcloudId":"907"`) {
			t.Fatalf("single publish with verifiedRecord=true failed: %d %s %s", code, out, errOut)
		}
	})
}

func TestBatchHoldingChangesDuringEarlierSave(t *testing.T) {
	audio := generateTestAudio(t, ".mp3", "3")
	replacement := generateTestAudio(t, ".mp3", "3", "-metadata", "title=Changed")
	for _, change := range []string{"removed", "replaced", "prior replaced"} {
		t.Run(change, func(t *testing.T) {
			env, f := newBatchCLIFixture(t, audio)
			dir := env.transferDir("909")
			if change == "prior replaced" {
				dir = env.priorDir
				f.cfg.PriorHoldingDir = dir
			}
			track := *f.likes[0].Track
			seedCompletedHolding(t, dir, track, testBatchRevision, transferSCDL, ".mp3", audio)
			ctx := context.Background()
			out, events, code := f.run(ctx, "", "discover", "soundcloud-likes", "--recent-batch")
			if code != 0 {
				t.Fatal(events)
			}
			_, rev := parseListing(t, out)
			changed := false
			commitCrashHook = func(step string) error {
				if step == "after_committed_receipt" && !changed {
					changed = true
					if err := os.Rename(dir, dir+".original"); err != nil {
						t.Fatal(err)
					}
					if change != "removed" {
						seedCompletedHolding(t, dir, track, testBatchRevision, transferSCDL, ".mp3", replacement)
					}
				}
				return nil
			}
			t.Cleanup(func() { commitCrashHook = nil })
			out, events, code = f.run(ctx, fmt.Sprintf(`{"revision":%q,"ids":["909","907"]}`, rev),
				"publish", "soundcloud-likes", "--selection-stdin", "--recent-batch")
			if !changed || code == 0 || out != "" || fakeOutput(t, "batch-order") != "907\n" {
				t.Fatalf("unexpected transfers %q: %d %s %s", fakeOutput(t, "batch-order"), code, out, events)
			}
			if got, err := os.ReadFile(env.archiveFile); err != nil || string(got) != "soundcloud 908\nsoundcloud 907\n" {
				t.Fatalf("unexpected archive %q, %v", got, err)
			}
			for _, path := range []string{filepath.Join(env.libRoot, "Newest [909].mp3"), filepath.Join(env.holdingDir, batchDirName, "pending.json")} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected file %s: %v", path, err)
				}
			}
		})
	}
}
