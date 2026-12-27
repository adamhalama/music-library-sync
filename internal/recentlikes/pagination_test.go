package recentlikes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
)

type multipageSpec struct {
	collection []like
	nextHref   any // string, nil, or raw value for malformed tests
	rawBody    []byte
}

type multipageTransport struct {
	t        *testing.T
	userID   string
	pages    map[string]multipageSpec
	onLikes  func(offset string, call int) *multipageSpec
	calls    map[string]int
	requests []string
	resolved map[string]track
}

func newMultipageTransport(t *testing.T, pages map[string]multipageSpec) *multipageTransport {
	t.Helper()
	return &multipageTransport{
		t:        t,
		userID:   "4242",
		pages:    pages,
		calls:    map[string]int{},
		resolved: map[string]track{},
	}
}

func (m *multipageTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if len(r.Cookies()) != 0 || r.Header.Get("Authorization") != "" || r.Method != http.MethodGet {
		m.t.Errorf("unexpected credentials or method in %s", r.URL)
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if r.URL.Scheme != "https" {
		m.t.Errorf("unexpected scheme %q", r.URL.Scheme)
		return response(400, nil), nil
	}
	m.requests = append(m.requests, r.URL.Host+r.URL.Path+"?"+r.URL.RawQuery)
	reply := func(v any) *http.Response {
		data, err := json.Marshal(v)
		if err != nil {
			m.t.Fatal(err)
		}
		return response(200, data)
	}
	q := r.URL.Query()
	switch r.URL.Host + r.URL.Path {
	case "soundcloud.com/discover":
		return response(200, []byte(`<script>window.__sc_hydration = [{"hydratable":"apiClient","data":{"id":"guest"}}];</script>`)), nil
	case "api-v2.soundcloud.com/resolve":
		if q.Get("client_id") != "guest" {
			m.t.Errorf("unexpected resolve client_id %q", q.Get("client_id"))
		}
		if q.Get("url") == profile {
			return reply(map[string]any{"kind": "user", "id": 4242, "permalink_url": profile}), nil
		}
		if tr, ok := m.resolved[q.Get("url")]; ok {
			return reply(tr), nil
		}
		for _, page := range m.pages {
			for _, l := range page.collection {
				if l.Track != nil && l.Track.Permalink == q.Get("url") {
					return reply(l.Track), nil
				}
			}
		}
		return response(404, nil), nil
	case "api-v2.soundcloud.com/users/" + m.userID + "/likes":
		if q.Get("limit") != strconv.Itoa(pageSize) || q.Get("linked_partitioning") != "1" || q.Get("client_id") != "guest" {
			m.t.Errorf("unexpected Likes query %s", r.URL.RawQuery)
		}
		if len(q) != 4 {
			m.t.Errorf("unexpected extra query parameters in %s", r.URL.RawQuery)
		}
		offset := q.Get("offset")
		m.calls[offset]++
		spec, ok := m.pages[offset]
		if m.onLikes != nil {
			if override := m.onLikes(offset, m.calls[offset]); override != nil {
				spec, ok = *override, true
			}
		}
		if !ok {
			m.t.Errorf("unexpected likes offset requested: %q", offset)
			return response(404, nil), nil
		}
		if spec.rawBody != nil {
			return response(200, spec.rawBody), nil
		}
		return reply(map[string]any{
			"collection": spec.collection,
			"next_href":  spec.nextHref,
		}), nil
	default:
		m.t.Errorf("unexpected request outside guest SoundCloud API: %s", r.URL.String())
		return response(404, nil), nil
	}
}

func makeLikeTrack(id uint64, title string, durationMS int64, at time.Time) like {
	tr := makeTrack(id, title, durationMS)
	return like{
		Kind:      "like",
		CreatedAt: at.UTC().Format(time.RFC3339),
		Track:     &tr,
	}
}

func makeLikePlaylist(id uint64, at time.Time) like {
	var l like
	raw := fmt.Sprintf(`{"kind":"like","created_at":%q,"playlist":{"kind":"playlist","id":%d}}`, at.UTC().Format(time.RFC3339), id)
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		panic(err)
	}
	return l
}

func likesNextHref(userID, offset string, includeLinked bool) string {
	q := url.Values{"offset": {offset}, "limit": {strconv.Itoa(pageSize)}}
	if includeLinked {
		q.Set("linked_partitioning", "1")
	}
	return apiBase + "/users/" + userID + "/likes?" + q.Encode()
}

func runWithConfig(t *testing.T, cfg settings, tr http.RoundTripper, stdin string, command ...string) (stdout, stderr string, code int) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(filepath.Dir(cfg.HoldingDir), "config-mp.json")
	writeFileMode(t, cfgPath, string(data), 0o600)
	var out, errOut bytes.Buffer
	args := append([]string{"--config", cfgPath, "library"}, command...)
	ctx := context.Background()
	code = report(ctx, run(ctx, args, strings.NewReader(stdin), &out, &errOut, tr), &errOut)
	return out.String(), errOut.String(), code
}

func TestMaxPagesConfigValidation(t *testing.T) {
	t.Run("rejects_invalid_and_non_batch_values", func(t *testing.T) {
		for name, tc := range map[string]struct {
			batch bool
			scdl  bool
			raw   string
		}{
			"negative":              {true, true, `-1`},
			"above_max":             {true, true, `21`},
			"large":                 {true, true, `100`},
			"null":                  {true, true, `null`},
			"string":                {true, true, `"2"`},
			"float":                 {true, true, `1.5`},
			"bool":                  {true, true, `true`},
			"single_default_one":    {false, false, `1`},
			"single_default_two":    {false, false, `2`},
			"single_scdl_one":       {false, true, `1`},
			"single_scdl_two":       {false, true, `2`},
			"batch_without_scdl":    {true, false, `2`},
			"single_default_null":   {false, false, `null`},
			"single_default_neg":    {false, false, `-2`},
			"single_default_twenty": {false, false, `20`},
		} {
			t.Run(name, func(t *testing.T) {
				env := newBatchTestEnv(t)
				cfg := env.cfg
				cfg.Batch = tc.batch
				if tc.scdl {
					cfg.TransferMode = transferSCDL
				} else {
					cfg.TransferMode = ""
				}
				data, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(data), `{`, `{"maxPages":`+tc.raw+`,`, 1)
				path := filepath.Join(env.root, "bad-maxpages.json")
				writeFileMode(t, path, edited, 0o600)

				tr := newMultipageTransport(t, nil)
				mode := "--recent-one"
				if tc.batch {
					mode = "--recent-batch"
				}
				var out, errOut bytes.Buffer
				ctx := context.Background()
				code := report(ctx, run(ctx, []string{"--config", path, "library", "discover", engine.LikesSourceID, mode}, strings.NewReader(""), &out, &errOut, tr), &errOut)
				if code != exitcode.InvalidConfig || out.Len() != 0 || len(tr.requests) != 0 {
					t.Fatalf("code=%d out=%q err=%q requests=%v", code, out.String(), errOut.String(), tr.requests)
				}
			})
		}
	})

	t.Run("omitted_and_zero_preserve_default_revision", func(t *testing.T) {
		env := newBatchTestEnv(t)
		baseTime := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
		page1 := []like{
			makeLikeTrack(1002, "Track Two", 180000, baseTime),
			makeLikeTrack(1001, "Cutoff", 180000, baseTime.Add(-time.Minute)),
		}
		env.cfg.CutoffTrackID = "1001"
		tr := newMultipageTransport(t, map[string]multipageSpec{
			"0": {collection: page1, nextHref: nil},
		})

		outOmitted, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
		if code != 0 {
			t.Fatalf("omitted discover failed: %d %s", code, errOut)
		}
		_, revOmitted := parseListing(t, outOmitted)

		// Explicit "maxPages": 0 must behave identically and produce the same revision.
		data, err := json.Marshal(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		zeroPath := filepath.Join(env.root, "zero-maxpages.json")
		writeFileMode(t, zeroPath, strings.Replace(string(data), `{`, `{"maxPages":0,`, 1), 0o600)
		var outZero, errZero bytes.Buffer
		ctx := context.Background()
		codeZero := report(ctx, run(ctx, []string{"--config", zeroPath, "library", "discover", engine.LikesSourceID, "--recent-batch"}, strings.NewReader(""), &outZero, &errZero, tr), &errZero)
		if codeZero != 0 {
			t.Fatalf("zero maxPages discover failed: %d %s", codeZero, errZero.String())
		}
		_, revZero := parseListing(t, outZero.String())
		if revZero != revOmitted {
			t.Fatalf("revZero=%s != revOmitted=%s", revZero, revOmitted)
		}

		// Explicit maxPages: 1 and maxPages: 20 are accepted in batch+scdl and bind into revision.
		env.cfg.MaxPages = 1
		outOne, errOne, codeOne := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
		if codeOne != 0 {
			t.Fatalf("maxPages=1 discover failed: %d %s", codeOne, errOne)
		}
		_, revOne := parseListing(t, outOne)
		if revOne == revOmitted {
			t.Fatal("explicit maxPages=1 did not bind into config revision")
		}

		env.cfg.MaxPages = 20
		outTwenty, errTwenty, codeTwenty := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
		if codeTwenty != 0 {
			t.Fatalf("maxPages=20 discover failed: %d %s", codeTwenty, errTwenty)
		}
		_, revTwenty := parseListing(t, outTwenty)
		if revTwenty == revOne {
			t.Fatal("maxPages=20 revision matched maxPages=1")
		}
	})
}

func TestMultipageDiscoverRealisticGapOver100(t *testing.T) {
	env := newBatchTestEnv(t)
	base := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)

	// Build 3 realistic pages spanning a 214-slot gap:
	// - Page 1: 100 items (includes playlist, history ID 908, long track, unknown preview track)
	// - Page 2: 99 items (<100 non-final page, includes history ID 700, playlist)
	// - Page 3: 40 items (cutoff at index 15 -> global slot 214, plus 24 older entries and next_href to page 4)
	var p1, p2, p3 []like
	slot := 0
	nextTime := func() time.Time {
		at := base.Add(-time.Duration(slot) * time.Minute)
		slot++
		return at
	}

	nextID := uint64(50000)
	for i := 0; i < 100; i++ {
		switch i {
		case 1:
			p1 = append(p1, makeLikePlaylist(8001, nextTime()))
		case 2:
			p1 = append(p1, makeLikeTrack(908, "History Page One", 180000, nextTime()))
		case 3:
			p1 = append(p1, makeLikeTrack(nextID, "Long Mix Page One", 1200001, nextTime()))
			nextID--
		case 4:
			l := makeLikeTrack(nextID, "Preview Track", 30000, nextTime())
			l.Track.FullDuration = "180000"
			p1 = append(p1, l)
			nextID--
		default:
			p1 = append(p1, makeLikeTrack(nextID, fmt.Sprintf("P1 Track %03d", i), 180000, nextTime()))
			nextID--
		}
	}
	for i := 0; i < 99; i++ {
		switch i {
		case 10:
			p2 = append(p2, makeLikeTrack(700, "History Page Two", 180000, nextTime()))
		case 20:
			p2 = append(p2, makeLikePlaylist(8002, nextTime()))
		default:
			p2 = append(p2, makeLikeTrack(nextID, fmt.Sprintf("P2 Track %03d", i), 180000, nextTime()))
			nextID--
		}
	}
	cutoffID := uint64(10005)
	for i := 0; i < 40; i++ {
		if i == 15 {
			p3 = append(p3, makeLikeTrack(cutoffID, "Exact Cutoff", 180000, nextTime()))
		} else {
			p3 = append(p3, makeLikeTrack(nextID, fmt.Sprintf("P3 Track %03d", i), 180000, nextTime()))
			nextID--
		}
	}

	c2 := "2026-02-10T10:21:00.000Z,track_likes,000049903"
	c3 := "2026-02-10T08:42:00.000Z,track_likes,000049806"
	tr := newMultipageTransport(t, map[string]multipageSpec{
		"0": {collection: p1, nextHref: likesNextHref("4242", c2, true)},
		c2:  {collection: p2, nextHref: likesNextHref("4242", c3, false)},
		c3:  {collection: p3, nextHref: likesNextHref("4242", "unreached-page-4", true)},
	})

	env.cfg.CutoffTrackID = strconv.FormatUint(cutoffID, 10)

	// Default (omitted maxPages) must stay single-page and refuse without fetching page 2.
	outDefault, errDefault, codeDefault := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if codeDefault == 0 || outDefault != "" || !strings.Contains(errDefault, "newest page") {
		t.Fatalf("default single-page expected refusal, got code=%d out=%q err=%q", codeDefault, outDefault, errDefault)
	}
	if tr.calls[c2] != 0 || tr.calls[c3] != 0 {
		t.Fatalf("default single-page fetched extra pages: %v", tr.calls)
	}

	// With maxPages=5, discovery traverses pages 1..3 only, stops at cutoff, and rechecks page 1.
	tr.calls = map[string]int{}
	tr.requests = nil
	env.cfg.MaxPages = 5
	out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if code != 0 {
		t.Fatalf("multipage discover failed: %d %s", code, errOut)
	}
	rows, rev := parseListing(t, out)

	// 100 + 99 + 15 = 214 slots before cutoff; minus 2 playlists and 2 history IDs = 210 visible rows.
	if len(rows) != 210 {
		t.Fatalf("len(rows) = %d, want 210", len(rows))
	}
	if tr.calls["0"] != 2 || tr.calls[c2] != 1 || tr.calls[c3] != 1 || tr.calls["unreached-page-4"] != 0 {
		t.Fatalf("unexpected page call counts: %v", tr.calls)
	}
	if rows[0].ID != "50000" || rows[0].Position != 1 || rows[0].Status != "new" {
		t.Fatalf("first row = %+v", rows[0])
	}
	if rows[1].Status != "long" || rows[2].Status != "unknown" {
		t.Fatalf("unexpected statuses at positions 2..3: %+v %+v", rows[1], rows[2])
	}
	lastBeforeCutoff := p3[14].Track.id()
	if rows[len(rows)-1].ID != lastBeforeCutoff || rows[len(rows)-1].Position != 210 || rows[len(rows)-1].Status != "new" {
		t.Fatalf("last row = %+v, want ID %s at 210", rows[len(rows)-1], lastBeforeCutoff)
	}
	for _, r := range rows {
		if r.ID == "908" || r.ID == "700" || r.ID == strconv.FormatUint(cutoffID, 10) {
			t.Fatalf("excluded ID %s appeared in visible rows", r.ID)
		}
	}

	// Repeated discovery produces the exact same stable revision.
	out2, errOut2, code2 := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if code2 != 0 {
		t.Fatalf("second discover failed: %d %s", code2, errOut2)
	}
	_, rev2 := parseListing(t, out2)
	if rev2 != rev {
		t.Fatalf("unstable multipage revision: %s vs %s", rev2, rev)
	}

	// Mutating an older slot AFTER cutoff on page 3 must change the revision.
	p3[20].Track.Title = "Renamed Older Track"
	outOlder, errOlder, codeOlder := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if codeOlder != 0 {
		t.Fatalf("discover after older rename failed: %d %s", codeOlder, errOlder)
	}
	_, revOlder := parseListing(t, outOlder)
	if revOlder == rev {
		t.Fatal("revision did not bind post-cutoff slot on final page")
	}
	p3[20].Track.Title = "P3 Track 020"

	// Mutating hasNext on page 3 must change the revision.
	tr.pages[c3] = multipageSpec{collection: p3, nextHref: nil}
	outNoNext, errNoNext, codeNoNext := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if codeNoNext != 0 {
		t.Fatalf("discover after next_href change failed: %d %s", codeNoNext, errNoNext)
	}
	_, revNoNext := parseListing(t, outNoNext)
	if revNoNext == rev {
		t.Fatal("revision did not bind final page hasNext")
	}
}

func TestMultipageStopsAtCutoffOnPage1WithoutExtraCalls(t *testing.T) {
	env := newBatchTestEnv(t)
	env.cfg.MaxPages = 5
	env.cfg.CutoffTrackID = "1001"
	base := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	tr := newMultipageTransport(t, map[string]multipageSpec{
		"0": {
			collection: []like{
				makeLikeTrack(1002, "Newest", 180000, base),
				makeLikeTrack(1001, "Cutoff", 180000, base.Add(-time.Minute)),
			},
			// Not traversed because cutoff is already on page 1.
			nextHref: "https://api-v2.soundcloud.com/more",
		},
	})
	out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if code != 0 {
		t.Fatalf("discover failed: %d %s", code, errOut)
	}
	rows, _ := parseListing(t, out)
	if len(rows) != 1 || rows[0].ID != "1002" {
		t.Fatalf("rows = %+v", rows)
	}
	if tr.calls["0"] != 1 {
		t.Fatalf("expected exactly 1 likes request when cutoff is on page 1, got %v", tr.calls)
	}
}

func TestMultipageLimitBoundsAndMissingCutoff(t *testing.T) {
	t.Run("exact_limit_20_succeeds", func(t *testing.T) {
		env := newBatchTestEnv(t)
		env.cfg.MaxPages = 20
		base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		pages := map[string]multipageSpec{}
		id := uint64(90000)
		for p := 0; p < 20; p++ {
			offset := "0"
			if p > 0 {
				offset = fmt.Sprintf("cursor-%02d", p)
			}
			var items []like
			for i := 0; i < 3; i++ {
				items = append(items, makeLikeTrack(id, fmt.Sprintf("T-%d", id), 120000, base.Add(-time.Duration(p*3+i)*time.Minute)))
				id--
			}
			var next any
			if p < 19 {
				next = likesNextHref("4242", fmt.Sprintf("cursor-%02d", p+1), true)
			}
			pages[offset] = multipageSpec{collection: items, nextHref: next}
		}
		cutoffID := strconv.FormatUint(id+1, 10) // Last item on page 20.
		env.cfg.CutoffTrackID = cutoffID

		tr := newMultipageTransport(t, pages)
		out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
		if code != 0 {
			t.Fatalf("20-page discover failed: %d %s", code, errOut)
		}
		rows, _ := parseListing(t, out)
		if len(rows) != 59 {
			t.Fatalf("len(rows) = %d, want 59", len(rows))
		}
	})

	t.Run("exceeds_maxPages_limit", func(t *testing.T) {
		env := newBatchTestEnv(t)
		env.cfg.MaxPages = 2
		env.cfg.CutoffTrackID = "1001"
		base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		tr := newMultipageTransport(t, map[string]multipageSpec{
			"0":  {collection: []like{makeLikeTrack(1005, "A", 120000, base)}, nextHref: likesNextHref("4242", "c2", true)},
			"c2": {collection: []like{makeLikeTrack(1004, "B", 120000, base.Add(-time.Minute))}, nextHref: likesNextHref("4242", "c3", true)},
			"c3": {collection: []like{makeLikeTrack(1001, "Cutoff", 120000, base.Add(-2*time.Minute))}, nextHref: nil},
		})
		out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
		if code == 0 || out != "" || !strings.Contains(errOut, "newest 2 pages") {
			t.Fatalf("expected limit failure, got code=%d out=%q err=%q", code, out, errOut)
		}
		if tr.calls["c3"] != 0 {
			t.Fatalf("exceeded maxPages limit by fetching page 3: %v", tr.calls)
		}
	})

	t.Run("end_of_feed_before_cutoff", func(t *testing.T) {
		for name, next := range map[string]any{"null": nil, "empty": ""} {
			t.Run(name, func(t *testing.T) {
				env := newBatchTestEnv(t)
				env.cfg.MaxPages = 5
				env.cfg.CutoffTrackID = "1001"
				base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
				tr := newMultipageTransport(t, map[string]multipageSpec{
					"0":  {collection: []like{makeLikeTrack(1005, "A", 120000, base)}, nextHref: likesNextHref("4242", "c2", true)},
					"c2": {collection: []like{makeLikeTrack(1004, "B", 120000, base.Add(-time.Minute))}, nextHref: next},
				})
				out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
				if code == 0 || out != "" || !strings.Contains(errOut, "end of Likes") {
					t.Fatalf("expected missing cutoff failure, got code=%d out=%q err=%q", code, out, errOut)
				}
			})
		}
	})

	t.Run("malformed_pages", func(t *testing.T) {
		base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		oversized := make([]like, pageSize+1)
		for i := range oversized {
			oversized[i] = makeLikeTrack(uint64(20000-i), fmt.Sprintf("T%d", i), 120000, base.Add(-time.Duration(i+10)*time.Minute))
		}
		for name, pages := range map[string]map[string]multipageSpec{
			"empty_page_with_next": {
				"0":  {collection: []like{makeLikeTrack(1005, "A", 120000, base)}, nextHref: likesNextHref("4242", "c2", true)},
				"c2": {collection: []like{}, nextHref: likesNextHref("4242", "c3", true)},
			},
			"missing_collection": {
				"0": {rawBody: []byte(`{"next_href":null}`)},
			},
			"non_string_next_href": {
				"0": {collection: []like{makeLikeTrack(1005, "A", 120000, base)}, nextHref: 12345},
			},
			"oversized_second_page": {
				"0":  {collection: []like{makeLikeTrack(30000, "A", 120000, base)}, nextHref: likesNextHref("4242", "c2", true)},
				"c2": {collection: oversized, nextHref: nil},
			},
		} {
			t.Run(name, func(t *testing.T) {
				env := newBatchTestEnv(t)
				env.cfg.MaxPages = 3
				env.cfg.CutoffTrackID = "1001"
				tr := newMultipageTransport(t, pages)
				out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
				if code == 0 || out != "" || errOut == "" {
					t.Fatalf("%s: expected failure, got code=%d out=%q err=%q", name, code, out, errOut)
				}
			})
		}
	})
}

func TestMultipageCrossPageTiesDuplicatesAndOrder(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	for name, build := range map[string]func() (p1, p2 []like){
		"cross_page_tie_non_cutoff": func() ([]like, []like) {
			return []like{
					makeLikeTrack(2004, "A", 120000, base),
					makeLikeTrack(2003, "B", 120000, base.Add(-time.Minute)),
				}, []like{
					makeLikeTrack(2002, "C", 120000, base.Add(-time.Minute)), // Tied with B across boundary.
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-2*time.Minute)),
				}
		},
		"cross_page_tie_at_cutoff": func() ([]like, []like) {
			return []like{
					makeLikeTrack(2004, "A", 120000, base),
					makeLikeTrack(2003, "B", 120000, base.Add(-time.Minute)),
				}, []like{
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-time.Minute)), // Tied with B across boundary.
					makeLikeTrack(2000, "Older", 120000, base.Add(-2*time.Minute)),
				}
		},
		"tie_after_cutoff_on_page2": func() ([]like, []like) {
			return []like{
					makeLikeTrack(2004, "A", 120000, base),
				}, []like{
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-time.Minute)),
					makeLikeTrack(2000, "Older Tied", 120000, base.Add(-time.Minute)),
				}
		},
		"cross_page_out_of_order": func() ([]like, []like) {
			return []like{
					makeLikeTrack(2004, "A", 120000, base),
					makeLikeTrack(2003, "B", 120000, base.Add(-2*time.Minute)),
				}, []like{
					makeLikeTrack(2002, "Newer Than B", 120000, base.Add(-time.Minute)),
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-3*time.Minute)),
				}
		},
		"cross_page_duplicate_track_before_cutoff": func() ([]like, []like) {
			return []like{
					makeLikeTrack(2004, "A", 120000, base),
					makeLikeTrack(2003, "B", 120000, base.Add(-time.Minute)),
				}, []like{
					makeLikeTrack(2003, "B Again", 120000, base.Add(-2*time.Minute)),
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-3*time.Minute)),
				}
		},
		"cross_page_duplicate_track_after_cutoff": func() ([]like, []like) {
			return []like{
					makeLikeTrack(2004, "A", 120000, base),
				}, []like{
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-time.Minute)),
					makeLikeTrack(2004, "A After Cutoff", 120000, base.Add(-2*time.Minute)),
				}
		},
		"duplicate_cutoff_on_page2": func() ([]like, []like) {
			return []like{
					makeLikeTrack(2004, "A", 120000, base),
				}, []like{
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-time.Minute)),
					makeLikeTrack(2001, "Cutoff Again", 120000, base.Add(-2*time.Minute)),
				}
		},
		"cross_page_duplicate_playlist": func() ([]like, []like) {
			return []like{
					makeLikePlaylist(777, base),
				}, []like{
					makeLikePlaylist(777, base.Add(-time.Minute)),
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-2*time.Minute)),
				}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newBatchTestEnv(t)
			env.cfg.MaxPages = 3
			env.cfg.CutoffTrackID = "2001"
			p1, p2 := build()
			tr := newMultipageTransport(t, map[string]multipageSpec{
				"0":  {collection: p1, nextHref: likesNextHref("4242", "c2", true)},
				"c2": {collection: p2, nextHref: nil},
			})
			out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
			if code == 0 || out != "" || errOut == "" {
				t.Fatalf("%s: expected failure, got code=%d out=%q err=%q", name, code, out, errOut)
			}
		})
	}

	t.Run("same_page_non_cutoff_tie_remains_allowed", func(t *testing.T) {
		env := newBatchTestEnv(t)
		env.cfg.MaxPages = 3
		env.cfg.CutoffTrackID = "2001"
		tr := newMultipageTransport(t, map[string]multipageSpec{
			"0": {
				collection: []like{makeLikeTrack(2004, "A", 120000, base)},
				nextHref:   likesNextHref("4242", "c2", true),
			},
			"c2": {
				collection: []like{
					makeLikeTrack(2003, "B", 120000, base.Add(-time.Minute)),
					makeLikeTrack(2002, "C Same Second", 120000, base.Add(-time.Minute)),
					makeLikeTrack(2001, "Cutoff", 120000, base.Add(-2*time.Minute)),
				},
				nextHref: nil,
			},
		})
		out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
		if code != 0 {
			t.Fatalf("same-page non-cutoff tie failed: %d %s", code, errOut)
		}
		rows, _ := parseListing(t, out)
		if got := statuses(rows); got != "2004:new 2003:new 2002:new" {
			t.Fatalf("rows = %q", got)
		}
	})
}

func TestMultipageBadLinksCyclesAndRedactedDiagnostics(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	badLinks := map[string]string{
		"http_scheme":            "http://api-v2.soundcloud.com/users/4242/likes?offset=tok1",
		"wrong_host":             "https://untrusted.invalid/users/4242/likes?offset=tok1",
		"lookalike_host":         "https://api-v2.soundcloud.com.untrusted.invalid/users/4242/likes?offset=tok1",
		"explicit_port_8443":     "https://api-v2.soundcloud.com:8443/users/4242/likes?offset=tok1",
		"explicit_port_443":      "https://api-v2.soundcloud.com:443/users/4242/likes?offset=tok1",
		"userinfo_credentials":   "https://user:secretpass@api-v2.soundcloud.com/users/4242/likes?offset=tok1",
		"different_user":         "https://api-v2.soundcloud.com/users/9999/likes?offset=tok1",
		"different_endpoint":     "https://api-v2.soundcloud.com/users/4242/tracks?offset=tok1",
		"trailing_slash":         "https://api-v2.soundcloud.com/users/4242/likes/?offset=tok1",
		"path_traversal":         "https://api-v2.soundcloud.com/users/4242/../9999/likes?offset=tok1",
		"percent_encoded_path":   "https://api-v2.soundcloud.com/users/4242/%6cikes?offset=tok1",
		"fragment":               "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1#frag",
		"empty_fragment":         "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1#",
		"relative_path":          "/users/4242/likes?offset=tok1",
		"missing_offset":         "https://api-v2.soundcloud.com/users/4242/likes?limit=100&linked_partitioning=1",
		"empty_offset":           "https://api-v2.soundcloud.com/users/4242/likes?offset=&limit=100",
		"repeated_offset":        "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&offset=tok2",
		"repeated_limit":         "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&limit=100&limit=100",
		"repeated_linked":        "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&linked_partitioning=1&linked_partitioning=1",
		"missing_equals":         "https://api-v2.soundcloud.com/users/4242/likes?offset",
		"oauth_token_param":      "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&oauth_token=topsecretval",
		"secret_token_param":     "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&secret_token=topsecretval",
		"access_token_param":     "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&access_token=topsecretval",
		"client_id_param":        "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&client_id=otherclient",
		"unknown_param":          "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&private_key=topsecretval",
		"limit_zero":             "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&limit=0",
		"limit_negative":         "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&limit=-1",
		"limit_over_page_size":   "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&limit=101",
		"limit_non_canonical":    "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&limit=0100",
		"linked_partitioning_0":  "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&linked_partitioning=0",
		"semicolon_separator":    "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1;limit=100",
		"bad_percent_escape":     "https://api-v2.soundcloud.com/users/4242/likes?offset=%ZZ",
		"empty_query_segment":    "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1&&limit=100",
		"whitespace_in_offset":   "https://api-v2.soundcloud.com/users/4242/likes?offset=tok%201",
		"control_char_in_url":    "https://api-v2.soundcloud.com/users/4242/likes?offset=tok1\r\n",
		"backslash_in_url":       "https://api-v2.soundcloud.com\\users/4242/likes?offset=tok1",
		"self_cycle_to_offset_0": "https://api-v2.soundcloud.com/users/4242/likes?offset=0&limit=100",
	}

	forbiddenInDiagnostics := []string{
		"http://", "https://", "soundcloud.com", "untrusted.invalid",
		"secretpass", "topsecretval", "oauth_token", "secret_token",
		"access_token", "client_id", "otherclient", "private_key", "tok1",
	}

	for name, badHref := range badLinks {
		t.Run(name, func(t *testing.T) {
			env := newBatchTestEnv(t)
			env.cfg.MaxPages = 3
			env.cfg.CutoffTrackID = "1001"
			tr := newMultipageTransport(t, map[string]multipageSpec{
				"0": {
					collection: []like{makeLikeTrack(1005, "A", 120000, base)},
					nextHref:   badHref,
				},
			})
			out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
			if code == 0 || out != "" || errOut == "" {
				t.Fatalf("%s: expected refusal, got code=%d out=%q err=%q", name, code, out, errOut)
			}
			if tr.calls["0"] != 1 || len(tr.calls) != 1 {
				t.Fatalf("%s: followed bad link, calls=%v", name, tr.calls)
			}
			for _, leak := range forbiddenInDiagnostics {
				if strings.Contains(errOut, leak) {
					t.Errorf("%s: diagnostic leaked %q in %q", name, leak, errOut)
				}
			}
		})
	}

	t.Run("multipage_cycle_c2_to_c3_to_c2", func(t *testing.T) {
		env := newBatchTestEnv(t)
		env.cfg.MaxPages = 5
		env.cfg.CutoffTrackID = "1001"
		tr := newMultipageTransport(t, map[string]multipageSpec{
			"0":  {collection: []like{makeLikeTrack(1005, "A", 120000, base)}, nextHref: likesNextHref("4242", "c2", true)},
			"c2": {collection: []like{makeLikeTrack(1004, "B", 120000, base.Add(-time.Minute))}, nextHref: likesNextHref("4242", "c3", true)},
			"c3": {collection: []like{makeLikeTrack(1003, "C", 120000, base.Add(-2*time.Minute))}, nextHref: likesNextHref("4242", "c2", true)},
		})
		out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
		if code == 0 || out != "" || !strings.Contains(errOut, "repeated a page") {
			t.Fatalf("expected cycle refusal, got code=%d out=%q err=%q", code, out, errOut)
		}
		if tr.calls["c2"] != 1 {
			t.Fatalf("re-fetched cyclic cursor c2: %v", tr.calls)
		}
	})
}

func TestMultipageChangedAndStaleListing(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	t.Run("page1_changes_during_multipage_discover", func(t *testing.T) {
		for name, mutate := range map[string]func(p1 []like, next string) multipageSpec{
			"new_like_inserted_at_head": func(p1 []like, next string) multipageSpec {
				return multipageSpec{
					collection: append([]like{makeLikeTrack(9999, "New Arrival", 120000, base.Add(time.Minute))}, p1...),
					nextHref:   next,
				}
			},
			"track_renamed_on_page1": func(p1 []like, next string) multipageSpec {
				changed := make([]like, len(p1))
				copy(changed, p1)
				cp := *changed[0].Track
				cp.Title = "Changed Mid Walk"
				changed[0].Track = &cp
				return multipageSpec{collection: changed, nextHref: next}
			},
			"cursor_drifted_on_page1": func(p1 []like, _ string) multipageSpec {
				return multipageSpec{collection: p1, nextHref: likesNextHref("4242", "drifted-cursor", true)}
			},
		} {
			t.Run(name, func(t *testing.T) {
				env := newBatchTestEnv(t)
				env.cfg.MaxPages = 3
				env.cfg.CutoffTrackID = "1001"
				p1 := []like{makeLikeTrack(1005, "A", 120000, base)}
				p2 := []like{
					makeLikeTrack(1004, "B", 120000, base.Add(-time.Minute)),
					makeLikeTrack(1001, "Cutoff", 120000, base.Add(-2*time.Minute)),
				}
				next1 := likesNextHref("4242", "c2", true)
				tr := newMultipageTransport(t, map[string]multipageSpec{
					"0":  {collection: p1, nextHref: next1},
					"c2": {collection: p2, nextHref: nil},
				})
				tr.onLikes = func(offset string, call int) *multipageSpec {
					if offset == "0" && call == 2 {
						m := mutate(p1, next1)
						return &m
					}
					return nil
				}
				out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
				if code == 0 || out != "" || !strings.Contains(errOut, "changed while reading pages") {
					t.Fatalf("%s: expected mid-walk change error, got code=%d out=%q err=%q", name, code, out, errOut)
				}
			})
		}
	})

	t.Run("publish_refuses_stale_multipage_listing", func(t *testing.T) {
		audio := generateTestAudio(t, ".mp3", "3")
		for name, mutate := range map[string]func(env *batchTestEnv, tr *multipageTransport){
			"new_like_on_page1": func(_ *batchTestEnv, tr *multipageTransport) {
				p := tr.pages["0"]
				p.collection = append([]like{makeLikeTrack(3000, "Fresh", 3000, base.Add(time.Minute))}, p.collection...)
				tr.pages["0"] = p
			},
			"page2_track_title_changed": func(_ *batchTestEnv, tr *multipageTransport) {
				tr.pages["c2"].collection[0].Track.Title = "Renamed On Page 2"
			},
			"page2_older_slot_changed": func(_ *batchTestEnv, tr *multipageTransport) {
				tr.pages["c2"].collection[2].Track.Title = "Older Renamed"
			},
			"config_maxPages_changed": func(env *batchTestEnv, _ *multipageTransport) {
				env.cfg.MaxPages = 4
			},
			"history_grew": func(env *batchTestEnv, _ *multipageTransport) {
				writeFileMode(t, env.archiveFile, "soundcloud 908\nsoundcloud 1004\n", 0o640)
			},
		} {
			t.Run(name, func(t *testing.T) {
				env, _ := newBatchCLIFixture(t, audio)
				env.cfg.MaxPages = 3
				env.cfg.CutoffTrackID = "1001"
				tr := newMultipageTransport(t, map[string]multipageSpec{
					"0": {
						collection: []like{makeLikeTrack(1005, "Page One Track", 3000, base)},
						nextHref:   likesNextHref("4242", "c2", true),
					},
					"c2": {
						collection: []like{
							makeLikeTrack(1004, "Page Two Track", 3000, base.Add(-time.Minute)),
							makeLikeTrack(1001, "Cutoff", 3000, base.Add(-2*time.Minute)),
							makeLikeTrack(1000, "Older", 3000, base.Add(-3*time.Minute)),
						},
						nextHref: nil,
					},
				})
				out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
				if code != 0 {
					t.Fatalf("discover failed: %d %s", code, errOut)
				}
				_, rev := parseListing(t, out)

				mutate(env, tr)
				snap := env.liveSnapshot()
				pubOut, _, pubCode := runWithConfig(t, env.cfg, tr, selection(rev, "1004"), "publish", engine.LikesSourceID, "--selection-stdin", "--recent-batch")
				if pubCode == 0 || pubOut != "" {
					t.Fatalf("%s: stale publish unexpectedly succeeded: code=%d out=%q", name, pubCode, pubOut)
				}
				if fakeOutput(t, "batch-order") != "" || env.liveSnapshot() != snap {
					t.Fatalf("%s: stale publish invoked scdl or modified live files", name)
				}
			})
		}
	})
}

func TestMultipageBatchPublishRepeatableAndPreservesUnselected(t *testing.T) {
	audio := generateTestAudio(t, ".mp3", "3")
	env := newBatchTestEnv(t)
	_ = newSCDLFixture(t, `
for arg do
    case "$arg" in https://api.soundcloud.com/tracks/*) id=${arg##*/} ;; esac
done
[ -n "$id" ] || exit 2
echo "$id" >> "$dir/batch-order"
if [ "$id" = 20099 ] && [ ! -f "$dir/retry-mp" ]; then exit 1; fi
cp "$dir/audio" "$id.mp3"
done_with "$id" "$id.mp3"
`, audio)
	writeFileMode(t, filepath.Join(fakeDir, "batch-order"), "", 0o600)
	_ = os.Remove(filepath.Join(fakeDir, "retry-mp"))
	t.Cleanup(func() { _ = os.Remove(filepath.Join(fakeDir, "retry-mp")) })

	base := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	// Realistic >100 gap across 2 pages:
	// Page 1: 100 tracks (IDs 20100 down to 20001)
	// Page 2: 20 tracks before cutoff (IDs 20000 down to 19981), cutoff 19980 at index 20, older 19979 at index 21.
	var p1, p2 []like
	for i := 0; i < 100; i++ {
		id := uint64(20100 - i)
		p1 = append(p1, makeLikeTrack(id, fmt.Sprintf("Track %d", id), 3000, base.Add(-time.Duration(i)*time.Minute)))
	}
	for i := 0; i < 22; i++ {
		id := uint64(20000 - i)
		p2 = append(p2, makeLikeTrack(id, fmt.Sprintf("Track %d", id), 3000, base.Add(-time.Duration(100+i)*time.Minute)))
	}

	env.cfg.CutoffTrackID = "19980"
	env.cfg.MaxPages = 3
	c2 := "2026-03-15T10:21:00.000Z,track_likes,000020001"
	tr := newMultipageTransport(t, map[string]multipageSpec{
		"0": {collection: p1, nextHref: likesNextHref("4242", c2, true)},
		c2:  {collection: p2, nextHref: likesNextHref("4242", "unused-page-3", true)},
	})

	// Run 1 discover: 120 dense newest-first rows across 2 pages.
	out1, errOut1, code1 := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if code1 != 0 {
		t.Fatalf("run 1 discover failed: %d %s", code1, errOut1)
	}
	rows1, rev1 := parseListing(t, out1)
	if len(rows1) != 120 {
		t.Fatalf("run 1 len(rows) = %d, want 120", len(rows1))
	}
	if rows1[0].ID != "20100" || rows1[0].Position != 1 || rows1[119].ID != "19981" || rows1[119].Position != 120 {
		t.Fatalf("unexpected endpoints: first=%+v last=%+v", rows1[0], rows1[119])
	}

	// Run 1 publish: select 3 tracks spanning page 1 (20100, 20099[fails]) and page 2 (19982),
	// passing IDs in unsorted order to verify oldest-first transfer and newest-first result reporting.
	sel1 := fmt.Sprintf(`{"revision":%q,"ids":["20099","19982","20100"]}`, rev1)
	pubOut1, pubErr1, pubCode1 := runWithConfig(t, env.cfg, tr, sel1, "publish", engine.LikesSourceID, "--selection-stdin", "--recent-batch")
	if pubCode1 != 0 {
		t.Fatalf("run 1 publish failed: %d %s", pubCode1, pubErr1)
	}
	var res1 result
	if err := json.Unmarshal([]byte(pubOut1), &res1); err != nil {
		t.Fatalf("parse run 1 result: %v %s", err, pubOut1)
	}
	if len(res1.Tracks) != 3 {
		t.Fatalf("run 1 tracks = %+v", res1.Tracks)
	}
	// Result must be newest-first with dense display positions from run 1.
	if res1.Tracks[0].ID != "20100" || res1.Tracks[0].Position != 1 || res1.Tracks[0].Publication != "published" ||
		res1.Tracks[1].ID != "20099" || res1.Tracks[1].Position != 2 || res1.Tracks[1].Publication != "unpublished" ||
		res1.Tracks[2].ID != "19982" || res1.Tracks[2].Position != 119 || res1.Tracks[2].Publication != "published" {
		t.Fatalf("unexpected run 1 result order/status: %+v", res1.Tracks)
	}
	// Transfers must execute strictly oldest-first: 19982 (page 2) -> 20099 (page 1, fails) -> 20100 (page 1).
	if got := fakeOutput(t, "batch-order"); got != "19982\n20099\n20100\n" {
		t.Fatalf("run 1 scdl transfer order = %q, want oldest-first 19982->20099->20100", got)
	}

	// Run 2 discover: same cutoffTrackId (never auto-moved!), 20100 and 19982 are now hidden in history,
	// while ALL 118 remaining unselected/failed tracks (including 20099 on page 1 and 19981 on page 2) remain offered!
	out2, errOut2, code2 := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if code2 != 0 {
		t.Fatalf("run 2 discover failed: %d %s", code2, errOut2)
	}
	rows2, rev2 := parseListing(t, out2)
	if len(rows2) != 118 {
		t.Fatalf("run 2 len(rows) = %d, want 118", len(rows2))
	}
	if rev2 == rev1 {
		t.Fatal("run 2 revision matched run 1 after history grew")
	}
	if rows2[0].ID != "20099" || rows2[0].Position != 1 || rows2[0].Status != "new" {
		t.Fatalf("run 2 first row = %+v, want failed track 20099 retryable at position 1", rows2[0])
	}
	if rows2[117].ID != "19981" || rows2[117].Position != 118 || rows2[117].Status != "new" {
		t.Fatalf("run 2 last row = %+v, want unselected older track 19981 at position 118", rows2[117])
	}

	// Run 2 publish: retry 20099 and also save previously unselected 19981 (page 2).
	writeFileMode(t, filepath.Join(fakeDir, "retry-mp"), "", 0o600)
	sel2 := fmt.Sprintf(`{"revision":%q,"ids":["20099","19981"]}`, rev2)
	pubOut2, pubErr2, pubCode2 := runWithConfig(t, env.cfg, tr, sel2, "publish", engine.LikesSourceID, "--selection-stdin", "--recent-batch")
	if pubCode2 != 0 {
		t.Fatalf("run 2 publish failed: %d %s", pubCode2, pubErr2)
	}
	var res2 result
	if err := json.Unmarshal([]byte(pubOut2), &res2); err != nil {
		t.Fatalf("parse run 2 result: %v %s", err, pubOut2)
	}
	if len(res2.Tracks) != 2 ||
		res2.Tracks[0].ID != "20099" || res2.Tracks[0].Position != 1 || res2.Tracks[0].Publication != "published" ||
		res2.Tracks[1].ID != "19981" || res2.Tracks[1].Position != 118 || res2.Tracks[1].Publication != "published" {
		t.Fatalf("unexpected run 2 result: %+v", res2.Tracks)
	}
	if got := fakeOutput(t, "batch-order"); got != "19982\n20099\n20100\n19981\n20099\n" {
		t.Fatalf("cumulative scdl order = %q", got)
	}

	// Verify state and archive recorded all 4 committed tracks in exact oldest-first commit order per run.
	wantArchive := "soundcloud 908\nsoundcloud 19982\nsoundcloud 20100\nsoundcloud 19981\nsoundcloud 20099\n"
	if got, err := os.ReadFile(env.archiveFile); err != nil || string(got) != wantArchive {
		t.Fatalf("archive = %q, err=%v, want %q", got, err, wantArchive)
	}
	for _, filename := range []string{
		"Track 19982 [19982].mp3",
		"Track 20100 [20100].mp3",
		"Track 19981 [19981].mp3",
		"Track 20099 [20099].mp3",
	} {
		if _, err := os.Stat(filepath.Join(env.libRoot, filename)); err != nil {
			t.Fatalf("missing published library file %s: %v", filename, err)
		}
	}
}

func TestReadSelectionLargeMultipageBatch(t *testing.T) {
	ids := make([]string, 1999)
	for i := range ids {
		ids[i] = fmt.Sprintf("90000000000000%05d", i+1)
	}
	payload, err := json.MarshalIndent(map[string]any{
		"revision": testBatchRevision,
		"ids":      ids,
	}, "", "        ")
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) <= 64<<10 {
		t.Fatalf("expected payload > 64 KiB, got %d", len(payload))
	}
	rev, gotIDs, err := readSelection(bytes.NewReader(payload), true)
	if err != nil {
		t.Fatalf("readSelection failed for large multipage batch: %v", err)
	}
	if rev != testBatchRevision || len(gotIDs) != len(ids) {
		t.Fatalf("got rev=%q len=%d", rev, len(gotIDs))
	}
	// Single-track mode keeps its 4 KiB cap, and batch mode enforces its 256 KiB cap.
	if _, _, err := readSelection(bytes.NewReader(payload), false); err == nil {
		t.Fatal("single-track readSelection accepted oversized payload")
	}
	oversized := append(bytes.Repeat([]byte(" "), 256<<10), []byte(selection(testBatchRevision, "907"))...)
	if _, _, err := readSelection(bytes.NewReader(oversized), true); err == nil {
		t.Fatal("batch readSelection accepted payload over 256 KiB")
	}
}

func TestNextHrefRebuildsCanonicalPaginationParameters(t *testing.T) {
	env := newBatchTestEnv(t)
	env.cfg.MaxPages = 3
	env.cfg.CutoffTrackID = "1001"
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tr := newMultipageTransport(t, map[string]multipageSpec{
		"0": {
			collection: []like{makeLikeTrack(1003, "A", 120000, base)},
			// Valid smaller limit and linked_partitioning=true: request must still rebuild with limit=100 and linked_partitioning=1.
			nextHref: apiBase + "/users/4242/likes?offset=2026-03-01T12%3A00%3A00.000Z&limit=50&linked_partitioning=true",
		},
		"2026-03-01T12:00:00.000Z": {
			collection: []like{
				makeLikeTrack(1002, "B", 120000, base.Add(-time.Minute)),
				makeLikeTrack(1001, "Cutoff", 120000, base.Add(-2*time.Minute)),
			},
			nextHref: nil,
		},
	})
	out, errOut, code := runWithConfig(t, env.cfg, tr, "", "discover", engine.LikesSourceID, "--recent-batch")
	if code != 0 {
		t.Fatalf("discover failed: %d %s", code, errOut)
	}
	rows, _ := parseListing(t, out)
	if got := statuses(rows); got != "1003:new 1002:new" {
		t.Fatalf("rows = %q", got)
	}
}
