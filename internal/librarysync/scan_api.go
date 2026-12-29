package librarysync

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

var scanHTTP = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type syncthingStatus struct {
	State     string `json:"state"`
	Paused    bool   `json:"paused"`
	NeedFiles *int   `json:"needFiles"`
}

func (s Scanner) syncthing(ctx context.Context) (*syncthingStatus, error) {
	settings := s.settings.Syncthing
	key, err := readSecret(settings.APIKeyFile, "UDL_SYNCTHING_API_KEY")
	if err != nil {
		return nil, fmt.Errorf("Syncthing API key: %w", err)
	}
	endpoint := strings.TrimRight(settings.APIURL, "/") + "/rest/db/status"
	params := url.Values{"folder": {settings.FolderID}}
	var status syncthingStatus
	if err := scanRequest(ctx, "Syncthing status", endpoint, params, key, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

func (s Scanner) syncthingWarning(ctx context.Context) string {
	status, err := s.syncthing(ctx)
	if err != nil {
		return "Syncthing status unavailable: " + err.Error()
	}
	var notes []string
	if status.Paused {
		notes = append(notes, "folder is paused")
	} else if status.State == "" {
		notes = append(notes, "folder state is missing")
	} else if status.State != "idle" {
		notes = append(notes, fmt.Sprintf("folder state is %q", status.State))
	}
	if status.NeedFiles == nil {
		if !status.Paused && status.State == "idle" {
			notes = append(notes, "pending file count is missing")
		}
	} else if *status.NeedFiles == 1 {
		notes = append(notes, "1 pending file")
	} else if *status.NeedFiles != 0 {
		notes = append(notes, fmt.Sprintf("%d pending files", *status.NeedFiles))
	}
	if len(notes) == 0 {
		return ""
	}
	return "Syncthing: " + strings.Join(notes, ", ")
}

type subsonicResponse struct {
	Response struct {
		Status     string `json:"status"`
		ScanStatus *struct {
			Scanning *bool   `json:"scanning"`
			LastScan *string `json:"lastScan"`
			Error    string  `json:"error"`
		} `json:"scanStatus"`
	} `json:"subsonic-response"`
}

func parseLastScan(raw *string) (time.Time, bool, error) {
	if raw == nil {
		return time.Time{}, false, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return time.Time{}, false, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, trimmed)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("invalid lastScan timestamp")
	}
	return parsed, true, nil
}

func (s Scanner) subsonicParams() (url.Values, error) {
	settings := s.settings.Navidrome
	password, err := readSecret(settings.PasswordFile, "UDL_NAVIDROME_PASSWORD")
	if err != nil {
		return nil, fmt.Errorf("Navidrome password: %w", err)
	}
	var saltBytes [16]byte
	if _, err := rand.Read(saltBytes[:]); err != nil {
		return nil, err
	}
	salt := hex.EncodeToString(saltBytes[:])
	sum := md5.Sum([]byte(password + salt))
	params := url.Values{
		"u": {settings.Username}, "t": {hex.EncodeToString(sum[:])},
		"s": {salt}, "v": {"1.16.1"}, "c": {"udl"}, "f": {"json"},
	}
	return params, nil
}

func (s Scanner) scanNavidrome(ctx context.Context) error {
	params, err := s.subsonicParams()
	if err != nil {
		return err
	}
	base := strings.TrimRight(s.settings.Navidrome.URL, "/") + "/rest/"
	request := func(method string) (subsonicResponse, error) {
		var response subsonicResponse
		label := "Navidrome " + method
		if err := scanRequest(ctx, label, base+method, params, "", &response); err != nil {
			return response, err
		}
		if response.Response.Status != "ok" {
			return response, fmt.Errorf("%s failed according to the Subsonic response", label)
		}
		return response, nil
	}

	var hasBeforeLastScan bool
	var beforeLastScan time.Time
	for {
		response, err := request("getScanStatus")
		if err != nil {
			return err
		}
		status := response.Response.ScanStatus
		if status == nil || status.Scanning == nil {
			return fmt.Errorf("Navidrome getScanStatus response is missing the scanning state")
		}
		if !*status.Scanning {
			ts, ok, err := parseLastScan(status.LastScan)
			if err != nil {
				return fmt.Errorf("Navidrome getScanStatus: %w", err)
			}
			hasBeforeLastScan = ok
			beforeLastScan = ts
			break
		}
		if err := pause(ctx, s.poll); err != nil {
			return fmt.Errorf("waiting for active Navidrome scan: %w", err)
		}
	}

	startResp, err := request("startScan")
	if err != nil {
		return err
	}
	observedScanning := false
	if status := startResp.Response.ScanStatus; status != nil && status.Scanning != nil && *status.Scanning {
		observedScanning = true
	}

	for {
		response, err := request("getScanStatus")
		if err != nil {
			return err
		}
		status := response.Response.ScanStatus
		if status == nil || status.Scanning == nil {
			return fmt.Errorf("Navidrome getScanStatus response is missing the scanning state")
		}
		if *status.Scanning {
			observedScanning = true
		} else {
			done := observedScanning || !hasBeforeLastScan
			if !done {
				afterLastScan, ok, err := parseLastScan(status.LastScan)
				if err != nil {
					return fmt.Errorf("Navidrome getScanStatus: %w", err)
				}
				done = !ok || afterLastScan.After(beforeLastScan)
			}
			if done {
				// A running scan can still report the previous scan's error.
				if status.Error != "" {
					return fmt.Errorf("Navidrome getScanStatus reported a scan error")
				}
				return nil
			}
		}
		if err := pause(ctx, s.poll); err != nil {
			return fmt.Errorf("waiting for Navidrome scan: %w", err)
		}
	}
}

func readSecret(file, env string) (string, error) {
	if value := os.Getenv(env); value != "" {
		return value, nil
	}
	if file == "" {
		return "", fmt.Errorf("configure the secret file or %s", env)
	}
	info, err := os.Stat(file)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%q must be a regular file with no group or world permissions (use chmod 600)", file)
	}
	fh, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	opened, err := fh.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) || opened.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("permissions or identity of secret file %q changed while opening", file)
	}
	payload, err := io.ReadAll(io.LimitReader(fh, 65537))
	if err != nil {
		return "", err
	}
	value := strings.TrimRight(string(payload), "\r\n")
	if value == "" || len(payload) > 65536 {
		return "", fmt.Errorf("secret file %q is empty or too large", file)
	}
	return value, nil
}

func scanRequest(ctx context.Context, label, endpoint string, params url.Values, apiKey string, result any) error {
	// net/http errors can contain the complete URL or an invalid header
	// value. Report the operation and status without either credential.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return fmt.Errorf("%s has an invalid endpoint", label)
	}
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	resp, err := scanHTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", label, ctx.Err())
		}
		return fmt.Errorf("%s HTTP request failed", label)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s returned HTTP %d", label, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result); err != nil {
		return fmt.Errorf("%s returned invalid JSON", label)
	}
	return nil
}
