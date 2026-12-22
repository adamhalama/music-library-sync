package recentlikes

import (
	"net/http"
	"time"
)

// newTransport makes direct requests. It ignores proxy settings and .netrc, and
// it leaves response bytes exactly as the provider sent them.
func newTransport() http.RoundTripper {
	return &http.Transport{
		DisableCompression:    true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
}
