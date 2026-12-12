package cli

import (
	"errors"
	"fmt"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
)

type tuiScreen int

const (
	tuiScreenMenu tuiScreen = iota
	tuiScreenGetStarted
	tuiScreenCredentials
	tuiScreenInteractiveSync
	tuiScreenPlaylists
	tuiScreenFreeDL
	tuiScreenRekordboxSync
	tuiScreenSync
	tuiScreenDoctor
	tuiScreenValidate
	tuiScreenConfigEditor
	tuiScreenInit
)

type tuiRootModel struct {
	app           *AppContext
	width         int
	height        int
	debugMessages bool
	lastMsgType   string

	screen           tuiScreen
	menuCursor       int
	menuItems        []string
	startupAttention *tuiStartupAttentionState

	onboardingModel     tuiOnboardingModel
	credentialsModel    tuiCredentialsModel
	syncModel           tuiSyncModel
	playlistModel       tuiPlaylistModel
	freeDLModel         tuiFreeDLModel
	rekordboxModel      tuiRekordboxModel
	doctorModel         tuiDoctorModel
	validateModel       tuiValidateModel
	configModel         tuiConfigEditorModel
	initModel           tuiInitModel
	playlistChildActive bool
	keptSongCount       int
	songWorkflowFailure int
}

func newTUIRootModel(app *AppContext, debugMessages bool) tuiRootModel {
	model := tuiRootModel{
		app:           app,
		debugMessages: debugMessages,
		menuItems:     []string{"Run Sync", "Playlists", "SoundCloud Free DL", "Rekordbox Sync", "Get Started", "Credentials", "Check System", "Advanced Config", "Quit"},
		screen:        tuiScreenMenu,
	}
	if startup, needsOnboarding := tuiDetectOnboardingState(app); needsOnboarding {
		model.openSetup(startup)
	} else {
		model.refreshStartupAttention()
	}
	return model
}

func (m *tuiRootModel) openSetup(startup tuiOnboardingStartupState) {
	if startup.Reason == tuiOnboardingReasonInvalidConfig {
		editor := newTUIConfigEditorModel(m.app)
		if editor.parseErr != nil {
			m.screen = tuiScreenConfigEditor
			m.configModel = editor
			return
		}
	}
	m.screen = tuiScreenGetStarted
	m.onboardingModel = newTUIOnboardingModel(m.app, startup)
}

func (m tuiRootModel) Init() tea.Cmd {
	return nil
}

func (m tuiRootModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.debugMessages {
		m.lastMsgType = fmt.Sprintf("%T", msg)
	}
	switch typed := msg.(type) {
	case tuiSyncDoneMsg:
		m.keptSongCount += len(typed.Result.KeptSongs)
		switch {
		case errors.Is(typed.Err, engine.ErrInterrupted):
			m.recordSongWorkflowFailure(exitcode.Interrupted)
		case typed.Err != nil:
			m.recordSongWorkflowFailure(exitcode.RuntimeFailure)
		case typed.Result.DependencyFailures > 0:
			m.recordSongWorkflowFailure(exitcode.MissingDependency)
		case typed.Result.Failed > 0:
			m.recordSongWorkflowFailure(exitcode.RuntimeFailure)
		}
	case tuiFreeDLApplyMsg:
		m.keptSongCount += len(typed.Result.Kept)
		if typed.Result.Failed > 0 {
			m.recordSongWorkflowFailure(exitcode.RuntimeFailure)
		}
	case tea.WindowSizeMsg:
		m.width = typed.Width
		m.height = typed.Height
		switch m.screen {
		case tuiScreenInteractiveSync, tuiScreenSync:
			m.syncModel.width = typed.Width
			m.syncModel.height = typed.Height
			next, cmd := m.syncModel.Update(msg)
			m.syncModel = next
			return m, cmd
		case tuiScreenFreeDL:
			m.freeDLModel.width = typed.Width
			m.freeDLModel.height = typed.Height
			next, cmd := m.freeDLModel.Update(msg)
			m.freeDLModel = next
			return m, cmd
		case tuiScreenPlaylists:
			next, cmd := m.playlistModel.Update(msg)
			m.playlistModel = next
			return m, cmd
		case tuiScreenRekordboxSync:
			next, cmd := m.rekordboxModel.Update(msg)
			m.rekordboxModel = next
			return m, cmd
		case tuiScreenGetStarted:
			next, cmd := m.onboardingModel.Update(msg)
			m.onboardingModel = next
			return m, cmd
		case tuiScreenCredentials:
			next, cmd := m.credentialsModel.Update(msg)
			m.credentialsModel = next
			return m, cmd
		case tuiScreenDoctor:
			next, cmd := m.doctorModel.Update(msg)
			m.doctorModel = next
			return m, cmd
		case tuiScreenValidate:
			next, cmd := m.validateModel.Update(msg)
			m.validateModel = next
			return m, cmd
		case tuiScreenConfigEditor:
			next, cmd := m.configModel.Update(msg)
			m.configModel = next
			return m, cmd
		case tuiScreenInit:
			next, cmd := m.initModel.Update(msg)
			m.initModel = next
			return m, cmd
		default:
			return m, nil
		}
	case tuiConfigEditorExitAcceptedMsg:
		if m.screen == tuiScreenConfigEditor {
			m.screen = tuiScreenMenu
			m.refreshStartupAttention()
		}
		return m, nil
	case tuiPlaylistOpenFreeDLMsg:
		m.screen = tuiScreenFreeDL
		m.playlistChildActive = true
		m.freeDLModel = newTUIFreeDLModelForPlaylist(m.app, typed.Definition, typed.Snapshot)
		return m, m.freeDLModel.Init()
	case tuiPlaylistOpenRekordboxMsg:
		m.screen = tuiScreenRekordboxSync
		m.playlistChildActive = true
		m.rekordboxModel = newTUIRekordboxModelForPlaylist(m.app, typed.Definition, typed.Snapshot)
		return m, m.rekordboxModel.Init()
	case tea.KeyMsg:
		if typed.String() == "c" && m.canOpenCredentialsShortcut() {
			return m.openCredentials(m.recommendedCredentialFocus())
		}
		if m.screen == tuiScreenMenu {
			switch typed.String() {
			case "ctrl+c", "q":
				return m, tea.Quit
			case "up", "k":
				if m.menuCursor > 0 {
					m.menuCursor--
				}
				return m, nil
			case "down", "j":
				if m.menuCursor < len(m.menuItems)-1 {
					m.menuCursor++
				}
				return m, nil
			case "enter":
				switch m.menuItems[m.menuCursor] {
				case "Get Started":
					startup, _ := tuiDetectOnboardingState(m.app)
					m.openSetup(startup)
					return m, nil
				case "Credentials":
					return m.openCredentials(m.recommendedCredentialFocus())
				case "Run Sync":
					m.screen = tuiScreenInteractiveSync
					m.syncModel = newTUISyncModel(m.app, tuiSyncWorkflowInteractive)
					return m, m.syncModel.Init()
				case "Playlists":
					m.screen = tuiScreenPlaylists
					m.playlistModel = newTUIPlaylistModel(m.app)
					return m, m.playlistModel.Init()
				case "SoundCloud Free DL":
					m.screen = tuiScreenFreeDL
					m.freeDLModel = newTUIFreeDLModel(m.app)
					return m, m.freeDLModel.Init()
				case "Rekordbox Sync":
					m.screen = tuiScreenRekordboxSync
					m.rekordboxModel = newTUIRekordboxModel(m.app)
					return m, m.rekordboxModel.Init()
				case "Check System":
					m.screen = tuiScreenDoctor
					m.doctorModel = newTUIDoctorModel(m.app)
					return m, m.doctorModel.Init()
				case "Advanced Config":
					m.screen = tuiScreenConfigEditor
					m.configModel = newTUIConfigEditorModel(m.app)
					return m, m.configModel.Init()
				default:
					return m, tea.Quit
				}
			}
		}
		if typed.String() == "esc" && m.canReturnToMenuOnEsc() {
			if m.playlistChildActive && (m.screen == tuiScreenFreeDL || m.screen == tuiScreenRekordboxSync) {
				m.screen = tuiScreenPlaylists
				m.playlistChildActive = false
				return m, nil
			}
			m.screen = tuiScreenMenu
			m.refreshStartupAttention()
			return m, nil
		}
	}

	switch m.screen {
	case tuiScreenGetStarted:
		next, cmd := m.onboardingModel.Update(msg)
		m.onboardingModel = next
		return m, cmd
	case tuiScreenCredentials:
		next, cmd := m.credentialsModel.Update(msg)
		m.credentialsModel = next
		return m, cmd
	case tuiScreenInteractiveSync, tuiScreenSync:
		m.syncModel.width = m.width
		m.syncModel.height = m.height
		next, cmd := m.syncModel.Update(msg)
		m.syncModel = next
		return m, cmd
	case tuiScreenPlaylists:
		next, cmd := m.playlistModel.Update(msg)
		m.playlistModel = next
		return m, cmd
	case tuiScreenFreeDL:
		m.freeDLModel.width = m.width
		m.freeDLModel.height = m.height
		next, cmd := m.freeDLModel.Update(msg)
		m.freeDLModel = next
		return m, cmd
	case tuiScreenRekordboxSync:
		next, cmd := m.rekordboxModel.Update(msg)
		m.rekordboxModel = next
		return m, cmd
	case tuiScreenDoctor:
		next, cmd := m.doctorModel.Update(msg)
		m.doctorModel = next
		return m, cmd
	case tuiScreenValidate:
		next, cmd := m.validateModel.Update(msg)
		m.validateModel = next
		return m, cmd
	case tuiScreenConfigEditor:
		next, cmd := m.configModel.Update(msg)
		m.configModel = next
		return m, cmd
	case tuiScreenInit:
		next, cmd := m.initModel.Update(msg)
		m.initModel = next
		return m, cmd
	default:
		return m, nil
	}
}

func (m tuiRootModel) canReturnToMenuOnEsc() bool {
	switch m.screen {
	case tuiScreenGetStarted:
		return m.onboardingModel.allowBack()
	case tuiScreenCredentials:
		return m.credentialsModel.allowBack()
	case tuiScreenInteractiveSync, tuiScreenSync:
		return !m.syncModel.running && !m.syncModel.longTrackList.open &&
			!m.syncModel.hasActivePlanPrompt() &&
			!m.syncModel.hasActiveInteractionPrompt() &&
			!m.syncModel.hasActivePlanLimitInput() &&
			!m.syncModel.hasActiveTimeoutInput()
	case tuiScreenFreeDL:
		return m.freeDLModel.allowBack()
	case tuiScreenPlaylists:
		return m.playlistModel.allowBack()
	case tuiScreenRekordboxSync:
		return m.rekordboxModel.allowBack()
	case tuiScreenInit:
		return m.initModel.allowBack()
	case tuiScreenConfigEditor:
		return m.configModel.allowBack()
	case tuiScreenMenu:
		return false
	default:
		return true
	}
}

func (m tuiRootModel) canOpenCredentialsShortcut() bool {
	switch m.screen {
	case tuiScreenMenu:
		return m.startupAttention != nil
	case tuiScreenDoctor:
		return true
	case tuiScreenInteractiveSync, tuiScreenSync:
		return !m.syncModel.running &&
			!m.syncModel.hasActivePlanPrompt() &&
			!m.syncModel.hasActiveInteractionPrompt() &&
			!m.syncModel.hasActivePlanLimitInput() &&
			!m.syncModel.hasActiveTimeoutInput()
	default:
		return false
	}
}

func (m tuiRootModel) recommendedCredentialFocus() auth.CredentialKind {
	switch m.screen {
	case tuiScreenMenu:
		if m.startupAttention != nil {
			return m.startupAttention.PrimaryKind
		}
		return ""
	case tuiScreenDoctor:
		return m.doctorModel.recommendedCredentialKind()
	case tuiScreenInteractiveSync, tuiScreenSync:
		return m.syncModel.recommendedCredentialKind()
	default:
		return ""
	}
}

func (m tuiRootModel) openCredentials(focus auth.CredentialKind) (tuiRootModel, tea.Cmd) {
	m.screen = tuiScreenCredentials
	if focus == "" && m.startupAttention != nil {
		focus = m.startupAttention.PrimaryKind
	}
	m.credentialsModel = newTUICredentialsModel(m.app, focus)
	return m, m.credentialsModel.Init()
}

func (m *tuiRootModel) refreshStartupAttention() {
	m.startupAttention = tuiDetectStartupAttentionFn(m.app)
}

func (m tuiRootModel) View() string {
	layout := newTUIShellLayout(m.width, m.height)
	return renderTUIShell(m.shellState(layout), layout)
}

func (m *tuiRootModel) recordSongWorkflowFailure(code int) {
	m.songWorkflowFailure = max(m.songWorkflowFailure, code)
}

func (m tuiRootModel) songWorkflowExit() error {
	if m.songWorkflowFailure != 0 {
		return withExitCode(m.songWorkflowFailure, fmt.Errorf("tui finished with failures and kept %d song file(s)", m.keptSongCount))
	}
	if m.keptSongCount > 0 {
		return withExitCode(exitcode.PartialSuccess, fmt.Errorf("tui kept %d song file(s)", m.keptSongCount))
	}
	return nil
}
