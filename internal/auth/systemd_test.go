package auth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSystemdCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("SCDL_CLIENT_ID", "")
	t.Setenv("UDL_DEEMIX_ARL", "")
	t.Setenv("UDL_SPOTIFY_CLIENT_ID", "")
	t.Setenv("UDL_SPOTIFY_CLIENT_SECRET", "")
	for name, value := range map[string]string{
		"soundcloud-client-id":  "fake-soundcloud",
		"deezer-arl":            "fake-deezer",
		"spotify-client-id":     "fake-spotify-id",
		"spotify-client-secret": "fake-spotify-secret",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, resolve := range map[string]func() (string, CredentialStorageSource, error){
		"fake-soundcloud": ResolveSoundCloudClientIDWithSource,
		"fake-deezer":     ResolveDeemixARLWithSource,
	} {
		if value, source, err := resolve(); err != nil || source != CredentialStorageSourceSystemd || value != name {
			t.Fatalf("systemd credential resolution failed: %v", err)
		}
	}
	creds, source, err := ResolveSpotifyCredentialsWithSource()
	if err != nil || source != CredentialStorageSourceSystemd || creds.ClientID != "fake-spotify-id" || creds.ClientSecret != "fake-spotify-secret" {
		t.Fatalf("Spotify credential resolution failed: %v", err)
	}
	t.Setenv("SCDL_CLIENT_ID", "override")
	if value, source, err := ResolveSoundCloudClientIDWithSource(); err != nil || source != CredentialStorageSourceEnv || value != "override" {
		t.Fatalf("environment did not override systemd credentials: %v", err)
	}
}
