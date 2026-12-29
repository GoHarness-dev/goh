package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
)

// liveEntries are the commands that work while a run is active. They only
// change what is shown; the others read or replace what the run is using.
var liveEntries = []paletteEntry{
	{"/steer", "Send a message into this run: /steer text"},
	{"/find", "Search this session: /find text"},
	{"/thinking", "Show or hide the model's reasoning"},
	{"/details", "Cycle tool details"},
	{"/timestamps", "Show or hide when each prompt was sent"},
	{"/sidebar", "Toggle session sidebar"},
}

// liveActions are the shortcuts that work while a run is active.
var liveActions = map[string]bool{
	"leader": true, "sidebar_toggle": true, "messages_first": true, "messages_last": true,
	"messages_previous": true, "messages_next": true, "messages_half_page_up": true, "messages_half_page_down": true,
}

// viewCommand runs a command that only changes what is shown, idle or not,
// and reports whether prompt was one.
func (m *model) viewCommand(prompt string) bool {
	name, argument, _ := strings.Cut(strings.TrimSpace(prompt), " ")
	if argument != "" && name != "/find" {
		return false
	}
	switch name {
	case "/find", "/thinking", "/details", "/timestamps", "/sidebar":
	default:
		return false
	}
	m.input, m.inputCursor = "", 0
	switch name {
	case "/find":
		m.startFind(argument)
	case "/thinking":
		m.toggleThinking()
	case "/details":
		m.toggleDetails()
	case "/timestamps":
		m.toggleTimestamps()
	case "/sidebar":
		m.hideSidebar = !m.hideSidebar
	}
	return true
}

// activeShortcut handles the configured shortcuts during a run: those that
// only move or change the view work, the others say why they do not.
func (m *model) activeShortcut(key string) (command tea.Cmd, handled bool) {
	m.resolveKeys()
	action, bound := m.keys.Direct[key], false
	if m.leader {
		m.leader = false
		m.status = "running"
		if action, bound = m.keys.Leader[key]; !bound {
			return nil, true
		}
	}
	if action == "" {
		return nil, false
	}
	if !liveActions[action] {
		m.status = "That shortcut works when this run has finished"
		return nil, true
	}
	_, command = m.runKeyAction(action)
	return command, true
}

func (m *model) resolveKeys() {
	if m.keys.Direct != nil {
		return
	}
	if m.a != nil {
		m.keys = keymapFor(&m.a.Config)
	} else {
		m.keys = keymapFor(nil)
	}
}
