// Package recentlikes saves recent SoundCloud Likes chosen by the user. Single
// mode writes one Like to a private holding directory without modifying the
// normal source; opt-in batch mode transfers selected Likes via scdl and commits
// them to the library, state and archive under the normal source lock.
package recentlikes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
)

const usage = "usage: udl-recent-likes --config <absolute.json> library discover " + engine.LikesSourceID + " --recent-one\n" +
	"       udl-recent-likes --config <absolute.json> library publish " + engine.LikesSourceID + " --selection-stdin --recent-one\n" +
	"       udl-recent-likes --config <absolute.json> library discover " + engine.LikesSourceID + " --recent-batch\n" +
	"       udl-recent-likes --config <absolute.json> library publish " + engine.LikesSourceID + " --selection-stdin --recent-batch"

var (
	errUsage  = errors.New(usage)
	errConfig = errors.New("invalid configuration")
)

type job struct {
	cfg       settings
	transport http.RoundTripper
	clientID  string
	stall     time.Duration
}

// listing is one validated page. rows holds only the visible tracks.
type listing struct {
	window       []string
	rows         []row
	tracks       map[string]track
	readyDigests map[string]string
	priorID      string
	revision     string
	history      string
}

type row struct {
	Type     string `json:"type"`
	Source   string `json:"sourceId"`
	ID       string `json:"soundcloudId"`
	Position int    `json:"position"`
	Title    string `json:"title"`
	Artist   string `json:"artist"`
	Duration int64  `json:"durationMs"`
	Status   string `json:"status"`
}

type result struct {
	Source string  `json:"sourceId"`
	Tracks []saved `json:"tracks"`
}

type saved struct {
	ID          string `json:"soundcloudId"`
	Position    int    `json:"position"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Outcome     string `json:"outcome"`
	Publication string `json:"publication"`
	Playback    string `json:"playback"`
	SHA256      string `json:"sha256,omitempty"`
}

// Main runs one command and returns its exit code.
func Main(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	return report(ctx, run(ctx, args, in, out, errOut, newTransport()), errOut)
}

func report(ctx context.Context, err error, errOut io.Writer) int {
	if err == nil {
		return exitcode.Success
	}
	fmt.Fprintln(errOut, "udl-recent-likes:", err)
	switch {
	case ctx.Err() != nil || errors.Is(err, engine.ErrInterrupted):
		return exitcode.Interrupted
	case errors.Is(err, errUsage):
		return exitcode.InvalidUsage
	case errors.Is(err, errConfig):
		return exitcode.InvalidConfig
	}
	return exitcode.RuntimeFailure
}

func run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, transport http.RoundTripper) error {
	var discover, batch bool
	if len(args) < 2 || args[0] != "--config" {
		return errUsage
	}
	if len(args) >= 4 && args[2] == "handoff" {
		return handoff(ctx, args[1], args[3:], in, out)
	}
	switch strings.Join(args[2:], " ") {
	case "library discover " + engine.LikesSourceID + " --recent-one":
		discover = true
	case "library publish " + engine.LikesSourceID + " --selection-stdin --recent-one":
	case "library discover " + engine.LikesSourceID + " --recent-batch":
		discover, batch = true, true
	case "library publish " + engine.LikesSourceID + " --selection-stdin --recent-batch":
		batch = true
	default:
		return errUsage
	}
	cfg, err := loadConfig(args[1])
	if err != nil {
		return fmt.Errorf("%w: %w", errConfig, err)
	}
	if batch && !cfg.Batch {
		return fmt.Errorf("%w: --recent-batch requires batch: true", errConfig)
	}
	if !batch && cfg.Batch {
		return fmt.Errorf("%w: --recent-one cannot be used with batch: true", errConfig)
	}
	var revision string
	var ids []string
	if !discover {
		if revision, ids, err = readSelection(in, batch); err != nil {
			return err
		}
	}

	// The downloader takes this same lock, so the history cannot change under
	// a listing or a transfer.
	// scdl inherits the lock in case this process is killed.
	ctx, release, busy, err := engine.LockSourceState(ctx, cfg.History.StateFile)
	if busy {
		return errors.New("the source is already syncing")
	}
	if err != nil {
		return fmt.Errorf("lock the source: %w", err)
	}
	defer release()

	j := &job{cfg: cfg, transport: transport, stall: time.Minute}
	if batch {
		pending, err := batchInspectPending(ctx, cfg)
		if err != nil {
			return err
		}
		if pending != nil {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			if discover {
				if err := enc.Encode(pending.discoveryRow()); err != nil {
					return err
				}
				if err := enc.Encode(map[string]any{
					"type":     "complete",
					"sourceId": engine.LikesSourceID,
					"count":    1,
					"revision": pending.revision,
				}); err != nil {
					return err
				}
			} else {
				if !pending.matchesApproval(revision, ids) {
					return fmt.Errorf("pending interrupted save for SoundCloud track %s requires its exact recovery approval: %w", pending.intent.SoundCloudID, engine.ErrDiscoveryChanged)
				}
				p := &progress{out: json.NewEncoder(errOut), id: pending.intent.SoundCloudID}
				p.emit("starting", "", 0)
				if err := finishPendingBatch(ctx, pending); err != nil {
					p.emit("finished", "failed", 0)
					return err
				}
				res := pending.publishedResult()
				p.committed(res.Tracks[0], 0)
				if err := enc.Encode(res); err != nil {
					return err
				}
			}
			_, err = out.Write(buf.Bytes())
			return err
		}
	} else if !discover {
		if err := j.unclaimed(); err != nil {
			return err
		}
	}
	list, err := j.list(ctx)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if discover {
		for _, r := range list.rows {
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		if err := enc.Encode(map[string]any{"type": "complete", "sourceId": engine.LikesSourceID, "count": len(list.rows), "revision": list.revision}); err != nil {
			return err
		}
	} else {
		var res result
		if batch {
			res, err = j.publishBatch(ctx, list, revision, ids, errOut)
		} else {
			res, err = j.publish(ctx, list, revision, ids[0], errOut)
		}
		if err != nil {
			return err
		}
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
	_, err = out.Write(buf.Bytes())
	return err
}

func (j *job) publish(ctx context.Context, list listing, revision, id string, events io.Writer) (result, error) {
	if list.revision != revision {
		return result{}, engine.ErrDiscoveryChanged
	}
	var picked row
	for _, r := range list.rows {
		if r.ID == id && r.Status == "new" {
			picked = r
		}
	}
	if picked.ID == "" {
		return result{}, errors.New("the selected track is not eligible")
	}
	// A missing tool must not use up the only transfer.
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			return result{}, fmt.Errorf("%s is required", tool)
		}
	}
	if err := j.confirm(ctx, list.tracks[id]); err != nil {
		return result{}, err
	}
	// Tools that ignore the lock can still change the history.
	if h, err := loadHistory(j.cfg); err != nil {
		return result{}, err
	} else if h.digest != list.history || j.status(h, list.tracks[id], false) != "new" {
		return result{}, engine.ErrDiscoveryChanged
	}

	p := &progress{out: json.NewEncoder(events), id: id}
	p.emit("starting", "", 0)
	sum, size, err := j.transfer(ctx, list.tracks[id], revision, p)
	if err != nil {
		p.emit("finished", "failed", 0)
		return result{}, err
	}
	res := result{Source: engine.LikesSourceID, Tracks: []saved{{
		ID: id, Position: picked.Position, Title: picked.Title, Artist: picked.Artist,
		Outcome: "new", Publication: "published", Playback: "unavailable", SHA256: sum,
	}}}
	if err := j.writeReceipt(res); err != nil {
		p.emit("finished", "failed", 0)
		return result{}, err
	}
	total := size
	if p.bytes != size {
		total = 0 // scdl adds tags after the last observed size.
	}
	p.emit("finished", "success", total)
	return res, nil
}

type progress struct {
	out   *json.Encoder
	id    string
	bytes int64
}

// A closed progress stream cannot undo a transfer, so errors are ignored.
func (p *progress) emit(phase, outcome string, total int64) {
	_ = p.out.Encode(struct {
		Type    string `json:"type"`
		Source  string `json:"sourceId"`
		ID      string `json:"soundcloudId"`
		Phase   string `json:"phase"`
		Outcome string `json:"outcome,omitempty"`
		Bytes   int64  `json:"bytes,omitempty"`
		Total   int64  `json:"totalBytes,omitempty"`
	}{"progress", engine.LikesSourceID, p.id, phase, outcome, p.bytes, total})
}
