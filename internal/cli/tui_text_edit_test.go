package cli

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestTUIInlineEditorsAcceptQAndCancelOnEscape(t *testing.T) {
	q := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")}
	esc := tea.KeyMsg{Type: tea.KeyEsc}

	credentials := tuiCredentialsModel{edit: &tuiCredentialsEditState{MaskInput: true}}
	credentials, _ = credentials.Update(q)
	if credentials.edit == nil || credentials.edit.Buffer != "q" {
		t.Fatal("credentials editor lost q")
	}
	credentials, _ = credentials.Update(esc)

	setup := tuiOnboardingModel{edit: &tuiOnboardingInlineEditState{}}
	setup, _ = setup.Update(q)
	if setup.edit == nil || setup.edit.Buffer != "q" {
		t.Fatal("onboarding editor lost q")
	}
	setup, _ = setup.Update(esc)

	editor := tuiConfigEditorModel{edit: &tuiConfigEditorInlineEditState{}}
	editor, _ = editor.Update(q)
	if editor.edit == nil || editor.edit.Buffer != "q" {
		t.Fatal("config editor lost q")
	}
	editor, _ = editor.Update(esc)

	free := tuiFreeDLModel{phase: tuiFreeDLPhaseConfig, configEdit: &tuiConfigEditorInlineEditState{}}
	free, _ = free.Update(q)
	if free.configEdit == nil || free.configEdit.Buffer != "q" {
		t.Fatal("Free DL config editor lost q")
	}
	free, _ = free.Update(esc)
	if credentials.edit != nil || setup.edit != nil || editor.edit != nil || free.configEdit != nil {
		t.Fatal("escape did not close every editor")
	}
}

func TestTUITextPromptKeys(t *testing.T) {
	newPrompt := func() *tuiInteractionPromptState {
		return &tuiInteractionPromptState{kind: tuiPromptKindInput, reply: make(chan tuiPromptResult, 1)}
	}
	sync := tuiSyncModel{running: true, interactionPrompt: newPrompt()}
	init := tuiInitModel{prompt: newPrompt()}
	timeout := tuiSyncModel{timeoutInputActive: true}
	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("q")},
		{Type: tea.KeyRunes, Runes: []rune("x")},
		{Type: tea.KeyRunes, Runes: []rune("ø🎧")},
		{Type: tea.KeyBackspace},
	} {
		sync, _ = sync.Update(key)
		init, _ = init.Update(key)
		timeout, _ = timeout.Update(key)
	}
	if sync.interactionPrompt == nil || sync.interactionPrompt.input != "qxø" || init.prompt == nil || init.prompt.input != "qxø" || timeout.timeoutInput != "qxø" {
		t.Fatal("text input should keep literal shortcut keys and remove one rune")
	}
	esc := tea.KeyMsg{Type: tea.KeyEsc}
	sync, _ = sync.Update(esc)
	init, _ = init.Update(esc)
	if sync.interactionPrompt != nil || init.prompt != nil {
		t.Fatal("escape did not cancel active prompts")
	}
}
