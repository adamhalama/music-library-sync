package engine

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPhoneSpotifyName(t *testing.T) {
	const id = "0123456789ABCDEFGHIJK1"
	name := phoneSpotifyName("Artist/Album/"+strings.Repeat("音", 82)+".flac", id)
	if len(name) > 255 || !utf8.ValidString(name) || strings.Contains(name, "/") || !strings.HasSuffix(name, " ["+id+"].flac") {
		t.Fatalf("unsafe or truncated recording identity %q", name)
	}
}

func TestPhoneSpotifyLocalFileInPlaylist(t *testing.T) {
	const first, second = "0123456789ABCDEFGHIJK1", "0123456789ABCDEFGHIJK2"
	items := []spotifyPlaylistItem{
		{URI: "spotify:track:" + first}, {URI: "spotify:local:artist:album:title:90"},
		{URI: "spotify:track:" + second}, {URI: "spotify:track:" + first},
	}
	order, err := spotifyPublicationOrder(items, true)
	if err != nil || len(order) != 3 || order[0] != first || order[1] != second || order[2] != first {
		t.Fatalf("phone playlist order %v: %v", order, err)
	}
	if _, err := spotifyPublicationOrder(items, false); err != errSpotifyPlaylistIncomplete {
		t.Fatalf("ordinary publication accepted a local file: %v", err)
	}
	for _, uri := range []string{"", "spotify:track:bad", "spotify:unknown:item"} {
		items[1].URI = uri
		if _, err := spotifyPublicationOrder(items, true); err != errSpotifyPlaylistIncomplete {
			t.Fatalf("phone accepted %q: %v", uri, err)
		}
	}
}
