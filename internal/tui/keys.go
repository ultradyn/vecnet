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
		m.onHelpKey(key)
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
		m.helpTop, m.helpEnd, m.helpRows = 0, 0, 0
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

// onHelpKey scrolls a help that is longer than the screen. One that shows whole
// closes on any key.
func (m *Model) onHelpKey(key string) {
	if m.helpRows == 0 { // the key came before the first frame of the help
		m.render()
	}
	top := m.helpTop
	switch key {
	case "j", "down":
		top++
	case "k", "up":
		top--
	case "pgdown", "space":
		top += m.helpRows
	case "pgup":
		top -= m.helpRows
	case "ctrl+d":
		top += m.helpRows / 2
	case "ctrl+u":
		top -= m.helpRows / 2
	case "g", "home":
		top = 0
	case "G", "end":
		top = m.helpEnd
	case "esc", "q", "?":
		m.Help = false
	}
	if m.helpEnd == 0 {
		m.Help = false
	}
	m.helpTop = min(max(top, 0), m.helpEnd)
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
