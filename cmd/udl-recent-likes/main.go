// Command udl-recent-likes saves recent SoundCloud Likes chosen by the user.
// Single mode writes one Like to a private holding directory; opt-in batch mode
// transfers selected Likes with scdl and commits them to the library, state and
// archive under the source lock.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/jaa/update-downloads/internal/recentlikes"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := recentlikes.Main(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
