package cli

import (
	"fmt"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/exitcode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"
)

func newTUICommand(app *AppContext) *cobra.Command {
	debugMessages := false
	cmd := &cobra.Command{
		Use:   "tui",
		Short: "Launch the main TUI setup and sync flow",
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			// Resolve ambiguity before onboarding can offer to replace a file.
			if strings.TrimSpace(app.Opts.ConfigPath) == "" {
				path, err := config.SelectPath("", "")
				if err != nil {
					return withExitCode(exitcode.InvalidConfig, err)
				}
				if user, err := config.UserConfigPath(); err == nil && path != user {
					app.Opts.ConfigPath = path
				}
			}
			defer func() {
				if recovered := recover(); recovered != nil {
					_, _ = fmt.Fprint(app.IO.Out, "\x1b[?25h")
					runErr = fmt.Errorf("tui panic recovered: %v", recovered)
				}
			}()
			tuiApp := *app
			tuiApp.tuiSongPromptUnavailable = songPromptInput(app) == nil
			model := newTUIRootModel(&tuiApp, debugMessages)
			program := tea.NewProgram(model, tea.WithAltScreen(), tea.WithInput(app.IO.In), tea.WithOutput(app.IO.Out))
			final, err := program.Run()
			if err != nil {
				return err
			}
			if state, ok := final.(tuiRootModel); ok {
				return state.songWorkflowExit()
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&debugMessages, "debug-messages", false, "Show Bubble Tea message tracing footer")
	return cmd
}
