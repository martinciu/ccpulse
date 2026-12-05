package tui

import (
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// TestSpringTickCmds pins the two spring-tick schedulers (#424): each Cmd
// fires springTickMsg carrying the generation passed at schedule time, and
// never before its cadence. Invoking these Cmds is safe in tests (≤150 ms,
// no goroutine) — unlike scheduleNowTick's, which must never be invoked.
func TestSpringTickCmds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cmd     func(int) tea.Cmd
		minWait time.Duration
	}{
		{"tick at springFPS cadence", springTickCmd, time.Second / time.Duration(springFPS)},
		{"hold at phaseHoldDuration", springHoldCmd, phaseHoldDuration},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			// Two schedules, two generations. Reassigning gen after the first
			// schedule must not leak into the first message: the parameter is
			// the capture (the #218 stacked-tick bug class).
			gen := 3
			cmdA := tt.cmd(gen)
			gen = 4
			cmdB := tt.cmd(gen)
			msgA, msgB := cmdA(), cmdB()
			if elapsed := time.Since(start); elapsed < tt.minWait {
				t.Errorf("fired after %v, want >= %v", elapsed, tt.minWait) // lower bound only: timers never fire early
			}
			if got, ok := msgA.(springTickMsg); !ok || got != (springTickMsg{gen: 3}) {
				t.Errorf("first Cmd's msg = %#v, want springTickMsg{gen: 3}", msgA)
			}
			if got, ok := msgB.(springTickMsg); !ok || got != (springTickMsg{gen: 4}) {
				t.Errorf("second Cmd's msg = %#v, want springTickMsg{gen: 4}", msgB)
			}
		})
	}
}
