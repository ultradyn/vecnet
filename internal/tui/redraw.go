package tui

import "time"

// The one-second tick runs always: it drives the slow refresh and the presence
// heartbeat. It draws a frame only when a text on screen reads differently by
// then. While a frame is drawn, every text that depends on the time notes when
// it next changes, and View gives the last frame again until the first of those.

// now is the client's clock. While a frame is drawn it stands still, so that a
// text and the change it notes come from one reading.
func (m *Model) now() time.Time {
	if !m.frameAt.IsZero() {
		return m.frameAt
	}
	return m.Now()
}

// content is the frame, drawn again only if a message or the time changed it.
// A clock that was set back makes every noted change too late, so it counts as
// one too. Round drops the monotonic reading, which such a step does not move.
func (m *Model) content() string {
	now := m.Now().Round(0)
	if m.frame != "" && !now.Before(m.drawnAt) && (m.redrawAt.IsZero() || now.Before(m.redrawAt)) {
		return m.frame
	}
	m.frameAt, m.drawnAt, m.redrawAt = now, now, time.Time{}
	m.frame = m.render()
	m.frameAt = time.Time{}
	m.drawn++
	return m.frame
}

// redrawOn notes that a text in this frame changes at the hub's time at.
// Outside a frame it does nothing.
func (m *Model) redrawOn(at time.Time) {
	at = at.Add(-m.hubOffset)
	if !m.frameAt.IsZero() && (m.redrawAt.IsZero() || at.Before(m.redrawAt)) {
		m.redrawAt = at
	}
}

// redrawNextTick is redrawOn for a text that may change with every tick.
func (m *Model) redrawNextTick() { m.redrawOn(m.HubNow()) }

// redrawStep notes the next change of a text that shows the whole units from
// at to now, or from now to at.
func (m *Model) redrawStep(at time.Time, unit time.Duration) {
	now := m.HubNow()
	if past := now.Sub(at); past >= 0 {
		m.redrawOn(at.Add((past/unit + 1) * unit))
		return
	}
	units := at.Sub(now) / unit
	if units == 0 {
		m.redrawOn(at)
		return
	}
	// 5m left reads so until less than that is left. The microsecond is more
	// than the text's own rounding.
	m.redrawOn(at.Add(-units*unit + time.Microsecond))
}

// redrawAge is redrawStep for an age, which stays at zero until at has been
// past for a second.
func (m *Model) redrawAge(at time.Time, days time.Duration) {
	age := m.HubNow().Sub(at)
	if age < 0 {
		m.redrawOn(at.Add(time.Second))
		return
	}
	m.redrawStep(at, spanUnit(age, days))
}

// spanUnit is the unit a span is shown in: seconds, minutes, hours, and days
// from the given length on.
func spanUnit(d, days time.Duration) time.Duration {
	switch d = d.Abs(); {
	case d < time.Minute:
		return time.Second
	case d < time.Hour:
		return time.Minute
	case d < days:
		return time.Hour
	}
	return 24 * time.Hour
}
