package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLikesOrderMergeSemantics(t *testing.T) {
	known := map[string]VerifiedMedia{
		"10":               {Path: "10.mp3"},
		"20":               {Path: "20.mp3"},
		"30":               {Path: "30.mp3"},
		"99":               {Path: "99.mp3"},
		"9007199254740993": {Path: "9007199254740993.mp3"},
	}

	if got := mergeLikesOrder([]string{"30", "10", "20"}, nil, nil); got != nil {
		t.Fatalf("empty known = %v, want nil", got)
	}
	// Non-monotonic IDs follow verified feed order; legacy unobserved IDs stay omitted.
	if got := mergeLikesOrder([]string{"10", "40", "30", "9007199254740993"}, nil, known); !slices.Equal(got, []string{"10", "30", "9007199254740993"}) {
		t.Fatalf("legacy observed = %v, want [10 30 9007199254740993]", got)
	}
	// New ID at top, delayed oldest inserted in feed position, absent previously ordered IDs kept as a stable tail.
	if got := mergeLikesOrder([]string{"20", "10"}, []string{"10", "30", "9007199254740993"}, known); !slices.Equal(got, []string{"20", "10", "30", "9007199254740993"}) {
		t.Fatalf("new top + tail = %v, want [20 10 30 9007199254740993]", got)
	}
	// Re-liked track returns to its verified feed position while remaining absent tracks preserve tail order.
	if got := mergeLikesOrder([]string{"9007199254740993", "10"}, []string{"20", "10", "30", "9007199254740993"}, known); !slices.Equal(got, []string{"9007199254740993", "10", "20", "30"}) {
		t.Fatalf("re-liked = %v, want [9007199254740993 10 20 30]", got)
	}
	// Duplicate feed/previous IDs are deduplicated and unknown IDs are excluded.
	if got := mergeLikesOrder([]string{"10", "10", "777"}, []string{"20", "20", "10", "888"}, known); !slices.Equal(got, []string{"10", "20"}) {
		t.Fatalf("dedup/filter = %v, want [10 20]", got)
	}
}

func TestLikesOrderLoadValidation(t *testing.T) {
	sum := strings.Repeat("a", 64)
	validFiles := fmt.Sprintf(`{"1":{"path":"1.mp3","sha256":%q,"size":10,"isrc":""},"2":{"path":"2.mp3","sha256":%q,"size":10,"isrc":""}}`, sum, sum)
	baseState := "soundcloud 1 1.mp3\n"

	for _, tc := range []struct {
		name      string
		orderJSON string
	}{
		{"null", `null`},
		{"string", `"1"`},
		{"object", `{}`},
		{"number", `1`},
		{"numeric_element", `[1]`},
		{"null_element", `[null]`},
		{"empty_id", `[""]`},
		{"non_numeric_id", `["abc"]`},
		{"whitespace_id", `[" 1"]`},
		{"duplicate_id", `["1","1"]`},
		{"unknown_id", `["999"]`},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			statePath := filepath.Join(t.TempDir(), "likes.scdl")
			if err := os.WriteFile(statePath, []byte(baseState), 0o600); err != nil {
				t.Fatal(err)
			}
			record := fmt.Sprintf(`{"url":"https://soundcloud.com/u/likes","library":"/lib","order":%s,"files":%s}`, tc.orderJSON, validFiles)
			if err := os.WriteFile(statePath+".verified.json", []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
			p := &likesPublication{library: "/lib", path: statePath, url: "https://soundcloud.com/u/likes", files: map[string]VerifiedMedia{}}
			if err := p.load(nil); err == nil {
				t.Fatalf("accepted malformed order %s", tc.orderJSON)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		body      string
		wantOrder []string
	}{
		{"legacy_absent", fmt.Sprintf(`{"url":"https://soundcloud.com/u/likes","library":"/lib","files":%s}`, validFiles), nil},
		{"empty_array", fmt.Sprintf(`{"url":"https://soundcloud.com/u/likes","library":"/lib","order":[],"files":%s}`, validFiles), []string{}},
		{"recorded", fmt.Sprintf(`{"url":"https://soundcloud.com/u/likes","library":"/lib","order":["1"],"files":%s}`, validFiles), []string{"1"}},
		{"with_pending_intent", fmt.Sprintf(`{"url":"https://soundcloud.com/u/likes","library":"/lib","order":["2","1"],"files":%s}`, validFiles), []string{"2", "1"}},
	} {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			statePath := filepath.Join(t.TempDir(), "likes.scdl")
			if err := os.WriteFile(statePath, []byte(baseState), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(statePath+".verified.json", []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			p := &likesPublication{library: "/lib", path: statePath, url: "https://soundcloud.com/u/likes", files: map[string]VerifiedMedia{}}
			if err := p.load(nil); err != nil {
				t.Fatalf("rejected valid record %s: %v", tc.name, err)
			}
			if !slices.Equal(p.order, tc.wantOrder) {
				t.Fatalf("loaded order = %v, want %v", p.order, tc.wantOrder)
			}
		})
	}

	t.Run("drop_missing_intent_from_order", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "likes.scdl")
		if err := os.WriteFile(statePath, []byte(baseState), 0o600); err != nil {
			t.Fatal(err)
		}
		record := fmt.Sprintf(`{"url":"https://soundcloud.com/u/likes","library":"/lib","order":["2","1"],"files":%s}`, validFiles)
		if err := os.WriteFile(statePath+".verified.json", []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		p := &likesPublication{library: "/lib", path: statePath, url: "https://soundcloud.com/u/likes", files: map[string]VerifiedMedia{}}
		if err := p.load(func(VerifiedMedia) error { return os.ErrNotExist }); err != nil {
			t.Fatalf("load with missing intent: %v", err)
		}
		if _, ok := p.files["2"]; ok {
			t.Fatal("missing intent remained in files")
		}
		if !slices.Equal(p.order, []string{"1"}) {
			t.Fatalf("order after dropping missing intent = %v, want [1]", p.order)
		}
	})

	t.Run("preserve_intent_on_recovery_error", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "likes.scdl")
		if err := os.WriteFile(statePath, []byte(baseState), 0o600); err != nil {
			t.Fatal(err)
		}
		record := fmt.Sprintf(`{"url":"https://soundcloud.com/u/likes","library":"/lib","order":["2","1"],"files":%s}`, validFiles)
		if err := os.WriteFile(statePath+".verified.json", []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		p := &likesPublication{library: "/lib", path: statePath, url: "https://soundcloud.com/u/likes", files: map[string]VerifiedMedia{}}
		ioErr := errors.New("stat failed")
		if err := p.load(func(VerifiedMedia) error { return ioErr }); !errors.Is(err, ioErr) {
			t.Fatalf("expected %v, got %v", ioErr, err)
		}
	})
}
