package tui_test

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	tapv1 "github.com/proto-tap/sql-tap/gen/tap/v1"
	"github.com/proto-tap/sql-tap/tui"
)

func runeKey(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

func press(t *testing.T, m tui.Model, keys ...tea.KeyMsg) tui.Model {
	t.Helper()

	for _, key := range keys {
		updated, _ := m.Update(key)
		next, ok := updated.(tui.Model)
		if !ok {
			t.Fatalf("Update(%q) returned %T, want tui.Model", key, updated)
		}
		m = next
	}
	return m
}

func jkEvents() []*tapv1.QueryEvent {
	return []*tapv1.QueryEvent{
		{Query: "SELECT jk FROM a"},
		{Query: "SELECT jk FROM b"},
		{Query: "SELECT jk FROM c"},
	}
}

func TestListNavigation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		down, up tea.KeyMsg
	}{
		{name: "j and k", down: runeKey('j'), up: runeKey('k')},
		{name: "arrows", down: tea.KeyMsg{Type: tea.KeyDown}, up: tea.KeyMsg{Type: tea.KeyUp}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			steps := []struct {
				key       tea.KeyMsg
				cursor    int
				following bool
			}{
				{key: tt.up, cursor: 0, following: false},
				{key: tt.down, cursor: 1, following: false},
				{key: tt.down, cursor: 2, following: true},
				{key: tt.down, cursor: 2, following: true},
				{key: tt.up, cursor: 1, following: false},
				{key: tt.up, cursor: 0, following: false},
			}

			m := tui.NewWithEvents(jkEvents())
			for i, step := range steps {
				m = press(t, m, step.key)
				if got := m.Cursor(); got != step.cursor {
					t.Errorf("step %d (%s): cursor = %d, want %d", i, step.key, got, step.cursor)
				}
				if got := m.Following(); got != step.following {
					t.Errorf("step %d (%s): following = %t, want %t", i, step.key, got, step.following)
				}
			}
		})
	}
}

func TestInputModeTypesJK(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		open  rune
		query func(tui.Model) string
	}{
		{name: "search", open: '/', query: tui.Model.SearchQuery},
		{name: "filter", open: 'f', query: tui.Model.FilterQuery},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			m := tui.NewWithEvents(jkEvents())
			m = press(t, m, tea.KeyMsg{Type: tea.KeyDown}, runeKey(tt.open), runeKey('j'), runeKey('k'))

			if got := tt.query(m); got != "jk" {
				t.Errorf("query = %q, want %q", got, "jk")
			}
			if got := m.Cursor(); got != 1 {
				t.Errorf("cursor = %d, want 1", got)
			}
		})
	}
}
