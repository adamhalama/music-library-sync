package cli

import (
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/librarysync"
	"github.com/spf13/cobra"
)

func lockPhone(cfg config.Config) (func(), error) {
	release, busy, err := engine.TryLockSourceState(filepath.Join(cfg.Defaults.StateDir, "phone.json"))
	if err != nil || busy {
		return nil, errors.New("phone source busy or unavailable")
	}
	return release, nil
}

func newPhoneHandoffCommand(app *AppContext) *cobra.Command {
	return &cobra.Command{Use: "phone-handoff <source> <init|history|refresh|manifest|file> [track-id sha256]", Short: "Serve verified selected recordings to the receiving library", Args: libraryArgs(cobra.RangeArgs(2, 4)), RunE: func(cmd *cobra.Command, args []string) error {
		if app.Opts.DryRun || !filepath.IsAbs(app.Opts.ConfigPath) {
			return errors.New("expected an absolute phone configuration")
		}
		cfg, err := config.LoadPublicationConfig(app.Opts.ConfigPath)
		if err != nil || librarysync.ValidatePhoneConfig(cfg, args[0]) != nil {
			return errors.New("invalid phone source configuration")
		}
		release, err := lockPhone(cfg)
		if err != nil {
			return err
		}
		defer release()
		src := cfg.Sources[0]
		if len(args) == 2 && args[1] == "refresh" {
			if err := engine.UpdatePhoneHistory(cfg, src, app.IO.In, false); err != nil {
				return err
			}
			return engine.PhoneHandoff(cfg, src, []string{"manifest"}, app.IO.Out)
		}
		if len(args) == 2 && (args[1] == "history" || args[1] == "init") {
			return engine.UpdatePhoneHistory(cfg, src, app.IO.In, args[1] == "init")
		}
		return engine.PhoneHandoff(cfg, src, args[1:], app.IO.Out)
	}}
}

func newPhoneLocalCommand(app *AppContext, receive bool) *cobra.Command {
	use, short, n := "phone-history <source>", "List protected local recording IDs", 1
	if receive {
		use, short, n = "phone-receive <source> <manifest> <track-id> <temporary-file>", "Install one received recording without replacing existing files", 4
	}
	return &cobra.Command{Use: use, Short: short, Args: libraryArgs(cobra.ExactArgs(n)), RunE: func(cmd *cobra.Command, args []string) error {
		if app.Opts.DryRun || !filepath.IsAbs(app.Opts.ConfigPath) {
			return errors.New("expected an absolute receiver configuration")
		}
		cfg, err := loadConfig(app)
		if err != nil {
			return err
		}
		src, err := engine.PhoneSource(cfg, args[0])
		if err != nil {
			return err
		}
		if receive {
			return engine.ReceivePhoneFile(cfg, src, args[1], args[2], args[3])
		}
		h, err := engine.LocalPhoneHistory(cfg, src)
		if err != nil {
			return err
		}
		return json.NewEncoder(app.IO.Out).Encode(h)
	}}
}
