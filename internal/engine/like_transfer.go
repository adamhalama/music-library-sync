package engine

import (
	"context"

	"github.com/jaa/update-downloads/internal/config"
)

// StageLike downloads one Like into an empty scratch directory with the same
// private state, ID check and file checks as a Likes publication. onGrowth
// gets the growing size of the media file and is never called after it returns.
func StageLike(
	ctx context.Context,
	scratch string,
	track SoundCloudRemoteTrack,
	onGrowth func(int64),
	download func(context.Context, config.Source) error,
) (relative, sha256Hex string, err error) {
	return stageLike(ctx, scratch, track, func(ctx context.Context, source config.Source) error {
		defer watchStageGrowth(ctx, scratch, onGrowth)()
		return download(ctx, source)
	})
}
