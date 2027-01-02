package cli

import (
	"context"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/freedl"
	"github.com/jaa/update-downloads/internal/playlists"
)

type recordingFreeDLPlanner struct {
	ordinary, playlist int
	ctx                context.Context
	events             chan freedl.CapturePlanEvent
}

func (p *recordingFreeDLPlanner) start(ctx context.Context) <-chan freedl.CapturePlanEvent {
	p.ctx = ctx
	p.events = make(chan freedl.CapturePlanEvent, 2)
	return p.events
}

func (p *recordingFreeDLPlanner) BuildCapturePlanProgress(ctx context.Context, _ config.Config, _ freedl.Job) <-chan freedl.CapturePlanEvent {
	p.ordinary++
	return p.start(ctx)
}

func (p *recordingFreeDLPlanner) BuildCapturePlanProgressForPlaylist(ctx context.Context, _ config.Config, _ freedl.Job, _ playlists.Snapshot) <-chan freedl.CapturePlanEvent {
	p.playlist++
	return p.start(ctx)
}

func TestFreeDLStartsOnlySelectedPlanner(t *testing.T) {
	for _, playlist := range []bool{false, true} {
		m := newTUIFreeDLModel(nil)
		if playlist {
			m = newTUIFreeDLModelForPlaylist(nil, playlists.Definition{}, playlists.Snapshot{})
		}
		p := &recordingFreeDLPlanner{}
		m.planner = p
		m.jobs = []freedl.Job{{ID: "test"}}
		m, _ = m.startPlan()
		m.cancel()
		if p.ordinary+p.playlist != 1 || (p.playlist == 1) != playlist {
			t.Fatalf("playlist=%v started %d ordinary and %d playlist workers", playlist, p.ordinary, p.playlist)
		}
	}
}

func TestFreeDLReplanIgnoresPreviousEventsAndClose(t *testing.T) {
	m := newTUIFreeDLModel(nil)
	p := &recordingFreeDLPlanner{}
	m.planner = p
	m.jobs = []freedl.Job{{ID: "test"}}
	m, oldWait := m.startPlan()
	oldCtx, oldEvents := p.ctx, p.events
	oldEvents <- freedl.CapturePlanEvent{Kind: freedl.CapturePlanEventRow, Row: freedl.PlanRow{RemoteID: "stale"}}
	oldEvents <- freedl.CapturePlanEvent{Kind: freedl.CapturePlanEventDone}
	close(oldEvents)

	m, wait := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if oldCtx.Err() != context.Canceled || p.ctx.Err() != nil {
		t.Fatal("replan must cancel only the old context")
	}
	p.events <- freedl.CapturePlanEvent{Kind: freedl.CapturePlanEventStarted, Plan: freedl.CapturePlan{RunID: "new"}}
	m, wait = m.Update(wait())
	for i := 0; i < 3; i++ {
		var next tea.Cmd
		m, next = m.Update(oldWait())
		if next != nil || m.phase != tuiFreeDLPhasePlanning || m.plan == nil || m.plan.RunID != "new" || len(m.plan.Rows) != 0 || m.err != nil || p.ctx.Err() != nil {
			t.Fatalf("stale event %d changed the current plan", i)
		}
	}
	p.events <- freedl.CapturePlanEvent{Kind: freedl.CapturePlanEventDone, Plan: freedl.CapturePlan{RunID: "new"}}
	m, wait = m.Update(wait())
	if wait != nil || m.phase != tuiFreeDLPhasePlan || m.plan.RunID != "new" || p.ctx.Err() != context.Canceled {
		t.Fatal("current plan did not finish cleanly")
	}
}
