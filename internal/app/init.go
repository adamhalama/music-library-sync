package app

import (
	"fmt"
	"os"

	"github.com/jaa/update-downloads/internal/config"
)

type InitRequest struct {
	ConfigPath string
	Force      bool
	NoInput    bool
	IsTTY      bool
}

type InitResult struct {
	ConfigPath string
	StateDir   string
	Canceled   bool
}

type InitUseCase struct{}

func (InitUseCase) Run(req InitRequest, interaction Interaction) (InitResult, error) {
	if interaction == nil {
		interaction = NoopInteraction{}
	}

	path, err := config.SelectPath(req.ConfigPath, "")
	if err != nil {
		return InitResult{}, err
	}

	if err := config.EnsureConfigDir(path); err != nil {
		return InitResult{}, err
	}

	original, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return InitResult{}, err
	}
	if err == nil && !req.Force {
		if req.NoInput || !req.IsTTY {
			return InitResult{}, fmt.Errorf("config already exists at %s (rerun with --force)", path)
		}
		confirmed, confirmErr := interaction.Confirm(fmt.Sprintf("Config already exists at %s. Overwrite?", path), false)
		if confirmErr != nil {
			return InitResult{}, confirmErr
		}
		if !confirmed {
			return InitResult{Canceled: true}, nil
		}
	}

	if err := config.WriteTemplate(path, original); err != nil {
		return InitResult{}, fmt.Errorf("write config file: %w", err)
	}

	stateDir, err := config.ExpandPath(config.DefaultConfig().Defaults.StateDir)
	if err != nil {
		return InitResult{}, fmt.Errorf("resolve state directory: %w", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return InitResult{}, fmt.Errorf("create state directory %s: %w", stateDir, err)
	}

	return InitResult{
		ConfigPath: path,
		StateDir:   stateDir,
	}, nil
}
