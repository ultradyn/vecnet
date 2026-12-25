package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
)

// updateKey is the single place a key is routed. See Mode for who gets what.
func (m *Model) updateKey(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	// Ctrl+Z suspends where Bubble Tea can stop the process. On Windows the
	// request is a no-op. A stop signal from another process is not handled.
	if key == "ctrl+z" {
		return tea.Suspend
	}
	if m.confirmQuit {
		m.confirmQuit = false
		if key == "y" {
			return m.quit()
		}
		return nil
	}
	switch m.Mode {
	case ModeCommand:
		return updateCommand(m, msg)
	case ModeInsert:
		switch key {
		case "ctrl+c", "ctrl+q":
			// q itself is text here: a composer has to be able to type it.
			m.confirmQuit = true
			return nil
		case "ctrl+l":
			return m.reloadAll()
		}
		return m.active().Update(msg, m)
	}
	if m.Help {
		if key == "ctrl+c" {
			return m.quit()
		}
		m.Help = false
		return nil
	}
	switch key {
	case "q", "ctrl+c", "ctrl+q":
		return m.quit()
	case "1", "2", "3", "4":
		m.prefsOn = false
		m.Tab = int(key[0] - '1')
		return nil
	case ":":
		m.Mode = ModeCommand
		m.Input = ""
		return nil
	case "?":
		m.Help = true
		return nil
	case "ctrl+l":
		return m.reloadAll()
	case "M":
		// One key releases capture. :mouse on takes it back. Insert mode never
		// reaches here, so M still types in a composer.
		if m.mouse {
			m.mouse = false
			m.Toast("mouse off; :mouse on captures again. Shift+drag selects text", false)
		}
		return nil
	}
	return m.active().Update(msg, m)
}

// updatePaste sends bracketed paste to whatever is taking text.
func (m *Model) updatePaste(msg tea.PasteMsg) tea.Cmd {
	switch m.Mode {
	case ModeCommand:
		return updateCommand(m, msg)
	case ModeInsert:
		return m.active().Update(msg, m)
	}
	return nil
}

// pasteBreaks writes every pasted line break as \n. tmux sends a bare \r for
// each one, which Clean and CleanBody drop as a control.
var pasteBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n")

func (m *Model) reloadAll() tea.Cmd {
	if m.stopped() {
		m.Toast(m.Conn+": "+m.restartHow(), true)
		return nil
	}
	tags := []string{TagAll, blobsPrefix + m.CurrentThread}
	if m.prefsOn {
		tags = append(tags, "prefs")
	}
	return m.Reload(tags...)
}
