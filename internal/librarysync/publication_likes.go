package librarysync

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

func (s Scanner) publishLikes(ctx context.Context, cfg config.Config, syncer *engine.Syncer, request *engine.PublicationRequest) (Publication, error) {
	var result Publication
	root := s.settings.Root
	source := cfg.Sources[0]
	fs := localFS{root: root}
	if path, err := appendPathSpelling(root, source.ID); err != nil || path != source.ID {
		return result, errors.New("invalid Likes destination")
	}
	if _, err := fs.path(source.ID); err != nil {
		return result, err
	}
	recoverPublishedLike := func(ctx context.Context, root, path, sum string) error {
		return verifyPublishedFile(ctx, root, source.ID, path, sum)
	}
	err := syncer.WithVerifiedLikes(ctx, cfg, source, request, PublishTrack, recoverPublishedLike, func(likes engine.LikesResult, verified map[string]engine.VerifiedMedia) error {
		rows := map[string]PublishedTrack{}
		files := map[string]engine.VerifiedMedia{}
		for _, like := range likes.Tracks {
			id := like.SoundCloudID
			row := PublishedTrack{SoundCloudID: id, Position: like.Position, Title: like.Title, Artist: like.Artist, Outcome: like.Outcome, Publication: like.Publication, Playback: like.Playback, SHA256: like.SHA256}
			if like.Publication == "published" {
				file := verified[id]
				info, err := fs.DeleteStat(ctx, filepath.Join(source.ID, file.Path))
				if err != nil || info == nil || info.Size != file.Size || file.SHA256 != like.SHA256 {
					return errors.New("published Like changed")
				}
				files[id] = file
			}
			rows[id] = row
		}
		s.confirmPlayback(ctx, files, rows, 2*time.Minute)
		result.SourceID = likes.SourceID
		result.Tracks = make([]PublishedTrack, 0, len(likes.Tracks))
		for _, like := range likes.Tracks {
			result.Tracks = append(result.Tracks, rows[like.SoundCloudID])
		}
		return ctx.Err()
	})
	return result, err
}
