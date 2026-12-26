package tui

import (
	"context"
	"errors"
	"net/url"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
	"github.com/XertroV/vecnet/internal/tui/theme"
)

var _ tea.Model = (*Model)(nil)

// Mode is how keys are routed.
type Mode int

const (
	// ModeNormal gives the shell its keys first, then the active screen.
	ModeNormal Mode = iota
	// ModeInsert gives every key to the active screen except ctrl+c, ctrl+q
	// (quit, with confirm) and ctrl+l (reload). A screen enters it for a
	// composer or an answer prompt and sets ModeNormal again when done.
	ModeInsert
	// ModeCommand gives every key to updateCommand.
	ModeCommand
)

func (m Mode) String() string {
	switch m {
	case ModeInsert:
		return "INSERT"
	case ModeCommand:
		return "COMMAND"
	}
	return "NORMAL"
}

// Connection states, as the top bar renders them.
const (
	ConnConnecting = "connecting"
	ConnLive       = "live"
	ConnOffline    = "reconnecting"
	// ConnRestarting is the hub announcing a restart: expected, so a warning.
	ConnRestarting = "restarting"
	ConnRejected   = "credential rejected"
	ConnDisabled   = "operator disabled"
	// ConnMoved is a relocated hub's refusal. The TUI does not follow by itself.
	ConnMoved = "hub moved"
)

// Tab indexes.
const (
	tabInbox = iota
	tabChat
	tabDash
	tabSubs
)

// tabNames are the tabs' stable names, indexed like the tab constants. Titles
// are for display and may carry counts.
var tabNames = []string{"inbox", "chat", "dash", "subs"}

// Command is one entry of the command line.
type Command struct {
	Help   string
	Hidden bool
	Run    func(m *Model, args []string) tea.Cmd
}

type toast struct {
	text  string
	bad   bool
	until time.Time
}

// Model is the whole TUI state. It is a tea.Model through its pointer; Update
// and View run on the program's goroutine, and commands must not touch it.
type Model struct {
	API           API
	Data          Data
	Mode          Mode
	Tab           int
	W, H          int
	Conn          string
	CurrentThread string
	Now           func() time.Time
	Commands      map[string]Command

	Profile, Hub string
	// th is every colour the frame draws (docs/design/tui-color.md). Run
	// detects its rung; a tea.BackgroundColorMsg swaps the dark or light set.
	th *theme.Theme
	// askBg sends tea.RequestBackgroundColor at start: the rung has a dark
	// and a light set and VECNET_TUI_BG did not pick one.
	askBg bool
	// Prio is the priority a new message from this client would carry.
	Prio string
	// mouse is terminal mouse capture. M or :mouse off releases it. Shift+drag
	// stays the terminal's native selection; this client draws none of its own.
	mouse bool
	// OtherLimit is how many Other Threads the chat list asks the hub for.
	OtherLimit int
	hits       []hit
	hitX, hitY int
	// Input is the command line's text; cmdline.go owns editing it.
	Input string
	// Help replaces the body with viewHelp.
	Help bool
	// The help's first line on show, its last possible one and the rows it had
	// in the last frame.
	helpTop, helpEnd, helpRows int

	screens []Screen
	// prefs is the read-only preferences view. It is not a numbered tab:
	// keys 1–4 stay on the existing screens, and :prefs opens this one.
	prefs   *prefsScreen
	prefsOn bool
	loc     *time.Location
	ctx     context.Context
	cancel  context.CancelFunc

	hubOffset   time.Duration
	started     time.Time
	lastSlow    time.Time
	beatEvery   time.Duration
	slowEvery   time.Duration
	toast       toast
	progress    string // a running command's line, which a passing toast gives back
	confirmQuit bool
	fatal       error
	moved       envelope.HubNotice // the move behind ConnMoved, if the hub said where

	// The last frame, empty once a message may have changed it; see redraw.go.
	frame    string
	frameAt  time.Time // the time of the frame being drawn, zero outside one
	drawnAt  time.Time // when frame was drawn
	redrawAt time.Time // when a text in frame next changes by itself; zero is never
	drawn    int       // frames drawn so far

	// Load bookkeeping; see data.go.
	inflight  map[string]bool
	dirty     map[string]bool
	waiters   []*waiter
	first     map[string]bool
	tailCh    chan tea.Msg
	accepting map[string]bool // delivery thread tags not yet covered by a paid ack
	stopTail  context.CancelFunc
	// heard is the newest delivery that an event announced. The inbox may list a
	// later one, whose reaction the log does not have before its event. What came
	// before the tail began, or was skipped by a reset, has no event: the first
	// inbox asked for after that announces it, and so does opening a delivery
	// from the inbox. gaps counts these, heardGaps is the last one so covered.
	heard           string
	gaps, heardGaps int
}

func newModel(ctx context.Context, o Options) *Model {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	beatEvery := o.BeatEvery
	if beatEvery == 0 {
		beatEvery = inboxBeatEvery
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Model{
		beatEvery:  beatEvery,
		slowEvery:  min(slowEvery, beatEvery),
		API:        o.API,
		Profile:    o.Profile,
		Hub:        o.Hub,
		th:         theme.New(theme.TrueColor, true),
		mouse:      true,
		OtherLimit: otherPage,
		Now:        now,
		Conn:       ConnConnecting,
		Prio:       "wake",
		Commands:   map[string]Command{},
		Data:       Data{Thread: map[string]*ThreadState{}, Errs: map[string]error{}},
		screens:    []Screen{newInboxScreen(), newChatScreen(), newDashScreen(), newSubsScreen()},
		prefs:      &prefsScreen{},
		loc:        time.Local,
		ctx:        ctx,
		cancel:     cancel,
		inflight:   map[string]bool{},
		dirty:      map[string]bool{},
		first:      map[string]bool{},
		accepting:  map[string]bool{},
		tailCh:     make(chan tea.Msg),
		stopTail:   func() {},
		gaps:       1,
	}
}

// Init starts the first load, the event tail and the clock.
func (m *Model) Init() tea.Cmd {
	m.started, m.lastSlow = m.Now(), m.Now()
	for _, key := range allKeys {
		m.first[key] = true
	}
	cmds := []tea.Cmd{m.Reload(TagAll), m.startTail(), m.listenTail(), tick()}
	if m.askBg {
		cmds = append(cmds, tea.RequestBackgroundColor)
	}
	return tea.Batch(cmds...)
}

// shown is the state the chat screen acts on: it opens the thread on display,
// marks it read while the tail is live and the end of its log shows, and waits
// for help or the command line to close. The wheel moves the log without a
// message to the screen.
type shown struct {
	tab                    int
	thread                 string
	mode                   Mode
	help, prefs, live, end bool
}

func (m *Model) shown() shown {
	chat, ok := m.active().(*chatScreen)
	return shown{m.Tab, m.CurrentThread, m.Mode, m.Help, m.prefsOn, m.Conn == ConnLive, ok && chat.showsEnd(m)}
}

// Update routes one message. What changes the shell's state reaches no screen
// by itself, so a change is followed by a chatWakeMsg.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	before, toast := m.shown(), m.toast
	cmd := m.route(msg)
	if m.shown() != before {
		cmd = tea.Batch(cmd, m.broadcast(chatWakeMsg{}))
	}
	rows := m.loadShownRows()
	// A tick changes nothing on screen but the toast it ends and what the time
	// changes, which the frame itself knows.
	if _, tick := msg.(tickMsg); !tick || m.toast != toast || rows != nil {
		m.frame = ""
	}
	return m, tea.Batch(cmd, rows)
}

// route handles one message. Shell messages stop here; anything else reaches
// every screen, so a screen's own command results find it.
func (m *Model) route(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		return m.updateKey(msg)
	case tea.ResumeMsg:
		// Bubble Tea has restored the terminal. ClearScreen forces a full
		// redraw, which re-applies the mouse mode declared by View.
		return tea.ClearScreen
	case tea.MouseClickMsg, tea.MouseWheelMsg, tea.MouseMotionMsg, tea.MouseReleaseMsg:
		return m.updateMouse(msg)
	case tea.PasteMsg:
		return m.updatePaste(msg)
	case tea.WindowSizeMsg:
		m.W, m.H = msg.Width, msg.Height
	case tea.BackgroundColorMsg:
		// Only an asked-for answer counts: VECNET_TUI_BG wins over the terminal.
		if m.askBg {
			m.th = theme.New(m.th.Profile(), msg.IsDark())
		}
		return nil
	case tickMsg:
		return m.onTick()
	case reloadMsg:
		return m.startLoads(msg.tags, nil)
	case loadMsg:
		return m.onLoad(msg)
	case tailStatusMsg:
		return tea.Batch(m.onTailStatus(msg.status), m.listenTail())
	case tailBatchMsg:
		return tea.Batch(m.onTailBatch(msg), m.listenTail())
	case tailAckMsg:
		return tea.Batch(m.onTailAck(), m.listenTail())
	case tailDoneMsg:
		return m.onTailDone(msg.err)
	}
	return m.broadcast(msg)
}

func (m *Model) broadcast(msg tea.Msg) tea.Cmd {
	cmds := make([]tea.Cmd, 0, len(m.screens))
	for _, s := range m.screens {
		cmds = append(cmds, s.Update(msg, m))
	}
	return tea.Batch(cmds...)
}

func (m *Model) active() Screen {
	if m.prefsOn && m.prefs != nil {
		return m.prefs
	}
	return m.screens[m.Tab]
}

// View draws the full-screen frame. It sets no frame background or
// foreground: the terminal's own show everywhere but the fills (design C2).
func (m *Model) View() tea.View {
	v := tea.NewView(m.content())
	v.AltScreen = true
	if m.mouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

// HubNow is the hub's clock: the client's plus the offset from the last snapshot's
// now. Countdowns use it, because the client's clock may be minutes out.
func (m *Model) HubNow() time.Time { return m.now().Add(m.hubOffset) }

// inboxKnown reports whether an inbox has ever loaded. Until then its empty
// lists and zero counts say nothing. The hub puts now in every snapshot.
func (m *Model) inboxKnown() bool { return m.Data.Inbox.Now != "" }

// noteHubNow takes the offset from a snapshot received at the client time at.
// An unreadable now keeps the last good offset.
func (m *Model) noteHubNow(now string, at time.Time) {
	if now == "" {
		return
	}
	if t, err := envelope.ParseTime(now); err == nil {
		m.hubOffset = t.Sub(at)
	}
}

const (
	toastGood = 2500 * time.Millisecond
	toastBad  = 6 * time.Second
)

// Toast shows msg on the command line for a few seconds. msg may hold
// peer-supplied text; it is cleaned here.
func (m *Model) Toast(msg string, bad bool) {
	d := toastGood
	if bad {
		d = toastBad
	}
	m.toast = toast{text: Clean(msg), bad: bad, until: m.Now().Add(d)}
}

// OpenThread leaves any Preferences overlay, switches to the chat tab, sets
// m.CurrentThread and loads it. The log opens at its end, where it is marked
// read, also when the thread was the current one and left scrolled up.
func (m *Model) OpenThread(id string) tea.Cmd {
	if id == "" {
		return nil
	}
	m.prefsOn = false
	m.Tab = tabChat
	m.CurrentThread = id
	for _, screen := range m.screens {
		if chat, ok := screen.(*chatScreen); ok {
			chat.thread = "" // for track
		}
	}
	if m.Data.Thread[id] == nil {
		m.Data.Thread[id] = &ThreadState{Loading: true}
	}
	// Started here, not through Reload: a thread held from before may be
	// behind, and must not pass for up to date until this load is in.
	return m.startLoads([]string{threadPrefix + id, blobsPrefix + id}, nil)
}

// quit ends the program and every request and tail it started.
func (m *Model) quit() tea.Cmd {
	m.cancel()
	return tea.Quit
}

// hubHost is the host of the hub URL, without credentials or path.
func hubHost(hub string) string {
	// Like opclient, TUI callers own public-HTTP policy. Never infer URL safety
	// from url.Parse succeeding, or return rejected input on parse failure.
	if err := hubid.CheckHubURL(hub); err != nil && !errors.Is(err, hubid.ErrPlainHTTP) {
		return "(unusable)"
	}
	if u, err := url.Parse(hub); err == nil && u.Host != "" {
		return Clean(u.Host)
	}
	return "(unusable)"
}
