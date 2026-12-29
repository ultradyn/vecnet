// Package localapi is what the local hub and its clients share: paths, wire
// types, fixed texts and the client for the hub's Unix socket. It imports only
// the standard library, so that hooks stay small.
package localapi

import (
	"encoding/json"
	"fmt"
	"regexp"
)

const (
	API    = 1 // sent by clients
	MinAPI = 1 // oldest the hub accepts; stays at the previous minor release's value

	HeaderAPI    = "Vecnet-Local-API"
	HeaderCaller = "Vecnet-Local-Caller"

	EnvOptOut = "VECNET_LOCAL"  // "0" keeps a session out
	EnvLaunch = "VECNET_LAUNCH" // launch token

	ClientClaude   = "claude"
	ClientAgy      = "agy"
	ClientCodex    = "codex"
	ClientPi       = "pi"
	ClientTerminal = "terminal"
)

// Codes of the error envelope.
const (
	CodeUnauthenticated       = "unauthenticated"
	CodeAPIUnsupported        = "api_unsupported"
	CodeInvalidBody           = "invalid_body"
	CodeInvalidValue          = "invalid_value"
	CodePayloadTooLarge       = "payload_too_large"
	CodeInternal              = "internal"
	CodeNotFound              = "not_found"
	CodeCallerUnknown         = "caller_unknown"
	CodeOptedOut              = "opted_out"
	CodeUnsupportedClient     = "unsupported_client"
	CodeSessionNotRegistered  = "session_not_registered"
	CodeHiddenConversation    = "hidden_conversation"
	CodeNotMainSession        = "not_main_session"
	CodeNotASession           = "not_a_session"
	CodeNotYourPeer           = "not_your_peer"
	CodeUnknownAddress        = "unknown_address"
	CodeAmbiguousAddress      = "ambiguous_address"
	CodeSelfAddress           = "self_address"
	CodeNotAddressable        = "not_addressable"
	CodeNoParent              = "no_parent"
	CodeMaxDepthExceeded      = "max_depth_exceeded"
	CodeThreadBudgetExhausted = "thread_budget_exhausted"
	CodeRateLimited           = "rate_limited"
)

// State is what a session is doing.
type State string

const (
	StateUnknown    State = "" // the client's file could not be read
	StateWorking    State = "working"
	StateIdle       State = "idle"
	StateWaiting    State = "waiting"
	StateNotRunning State = "not_running"
)

var sessionID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// ValidSessionID reports whether s can be a client's session id. Such an id
// never contains the ':' of an address.
func ValidSessionID(s string) bool { return sessionID.MatchString(s) }

var launchToken = regexp.MustCompile(`^vn_launch_[A-Za-z0-9_-]{43}$`)

// ValidLaunchToken reports whether s has the form of a single-use launch token.
func ValidLaunchToken(s string) bool { return launchToken.MatchString(s) }

// Address is how other sessions name this one. A machine has one terminal
// peer, so its address has no id.
func Address(client, id string) string {
	if client == ClientTerminal {
		return ClientTerminal
	}
	return client + ":" + id
}

// Caller is the value of HeaderCaller: how the hub finds the calling session.
type Caller string

const (
	CallerNone      Caller = ""
	CallerShell     Caller = "shell"
	CallerClaudeMCP Caller = "mcp claude"
)

// CallerAgyMCP names the conversation of one agy tool call. root falls back to
// conversation when empty. Both must be valid session ids.
func CallerAgyMCP(root, conversation string) Caller {
	if root == "" {
		root = conversation
	}
	return Caller("mcp agy " + root + " " + conversation)
}

// Error is a refusal by the hub.
type Error struct {
	Status        int
	Code, Message string
	Details       map[string]any
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("local hub %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("local hub %d %s: %s", e.Status, e.Code, e.Message)
}

// HubTooOld reports whether e is the refusal of a hub that is older than this
// program. An update or `enable` is about to replace such a hub.
func (e *Error) HubTooOld() bool {
	most, ok := e.Details["max"].(float64)
	return e.Code == CodeAPIUnsupported && ok && most < API
}

// HookRequest is the body of /hook and /waiter.
type HookRequest struct {
	Client       string `json:"client"`
	Event        string `json:"event"` // session-start, prompt, tool or stop
	SessionID    string `json:"session_id"`
	Source       string `json:"source"` // Claude's SessionStart only
	ClientDir    string `json:"client_dir"`
	Cwd          string `json:"cwd"`
	Title        string `json:"title"`
	Model        string `json:"model"`
	TmuxPane     string `json:"tmux_pane"`
	Continuation bool   `json:"continuation"` // agy's Stop only, like Termination
	Termination  string `json:"termination"`
	LaunchToken  string `json:"launch_token"`
	Background   bool   `json:"background"` // Claude's Stop only: an agent or a teammate still works
	Teammate     bool   `json:"teammate"`   // Claude's Stop only: a teammate is among them
	Retry        bool   `json:"retry"`      // a waiter asks again; its session has done nothing
}

// HookResponse is what a hook run may show. Registered false means: stay silent.
type HookResponse struct {
	API        int       `json:"api"`
	Registered bool      `json:"registered"`
	Peer       string    `json:"peer"`
	Address    string    `json:"address"`
	Name       string    `json:"name"`
	Lease      string    `json:"lease"`
	Messages   []Message `json:"messages"`
	More       int       `json:"more"`
	Notices    []Notice  `json:"notices"`
	AskWait    bool      `json:"ask_wait"`
}

// MarshalJSON keeps empty collections in HookResponse non-null.
func (v HookResponse) MarshalJSON() ([]byte, error) {
	type plain HookResponse
	if v.Messages == nil {
		v.Messages = []Message{}
	}
	if v.Notices == nil {
		v.Notices = []Notice{}
	}
	return json.Marshal(plain(v))
}

// Message is one message as its reader sees it. DeliveryID is empty when the
// message was not sent to the caller.
type Message struct {
	MessageID  string  `json:"message_id"`
	ThreadID   string  `json:"thread_id"`
	DeliveryID string  `json:"delivery_id,omitempty"`
	InReplyTo  *string `json:"in_reply_to"`
	From       string  `json:"from"`
	FromName   string  `json:"from_name"`
	To         string  `json:"to"`
	Hold       bool    `json:"hold"`
	SentAt     string  `json:"sent_at"`
	Text       string  `json:"text"`
	Truncated  bool    `json:"truncated"` // the stored text is longer
	Status     string  `json:"status"`    // the recipient's: waiting, cut or shown
}

// Notice is one line from the hub itself.
type Notice struct {
	ID   int64  `json:"id"`
	Text string `json:"text"`
}

// ShownRequest reports what was written in full to the client.
type ShownRequest struct {
	Peer    string      `json:"peer"`
	Lease   string      `json:"lease"`
	Items   []ShownItem `json:"items"`
	Notices []int64     `json:"notices"`
}

// MarshalJSON keeps empty collections in ShownRequest non-null.
func (v ShownRequest) MarshalJSON() ([]byte, error) {
	type plain ShownRequest
	if v.Items == nil {
		v.Items = []ShownItem{}
	}
	if v.Notices == nil {
		v.Notices = []int64{}
	}
	return json.Marshal(plain(v))
}

// ShownItem is one shown message. Full is true only for its whole stored text.
type ShownItem struct {
	DeliveryID string `json:"delivery_id"`
	Full       bool   `json:"full"`
}

// ExcludeRequest keeps the calling process out.
type ExcludeRequest struct {
	Client    string `json:"client"`
	SessionID string `json:"session_id"`
}

// The results of a wait.
const (
	WaitWake      = "wake"       // a message is waiting, and was claimed for this wake
	WaitNotNeeded = "not_needed" // nothing will come of it, or another wait serves the session
	WaitRestart   = "restart"    // ask again after RetryMS
)

// WaitResponse ends a wait.
type WaitResponse struct {
	API     int    `json:"api"`
	Result  string `json:"result"`
	RetryMS int    `json:"retry_ms"`
}

// Whoami describes the caller. Parent is an address.
type Whoami struct {
	API     int     `json:"api"`
	Address string  `json:"address"`
	Name    string  `json:"name"`
	Client  string  `json:"client"`
	Parent  *string `json:"parent"`
	Wake    bool    `json:"wake"`
}

// SendRequest starts a thread. The hub stores one message for each Key,
// however often the request is repeated.
type SendRequest struct {
	To   string `json:"to"`
	Text string `json:"text"`
	Hold bool   `json:"hold"`
	Key  string `json:"key"`
}

// ReplyRequest continues the thread of MessageID. Key is as in SendRequest.
type ReplyRequest struct {
	MessageID string `json:"message_id"`
	Text      string `json:"text"`
	Hold      bool   `json:"hold"`
	Key       string `json:"key"`
}

// SendResponse answers a send and a reply. Next is a result of NextFor.
type SendResponse struct {
	API       int    `json:"api"`
	MessageID string `json:"message_id"`
	ThreadID  string `json:"thread_id"`
	To        string `json:"to"`
	ToName    string `json:"to_name"`
	Stored    bool   `json:"stored"`
	Next      string `json:"next"`
}

// Candidate is one match of an ambiguous address, in the error's details.
type Candidate struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	State   State  `json:"state"`
	Cwd     string `json:"cwd"`
	PID     int    `json:"pid"`
}

// Inbox is what the caller has not yet been shown in full.
type Inbox struct {
	API      int       `json:"api"`
	Peer     string    `json:"peer"`
	Lease    string    `json:"lease"`
	Messages []Message `json:"messages"`
	More     int       `json:"more"`
}

// MarshalJSON keeps empty collections in Inbox non-null.
func (v Inbox) MarshalJSON() ([]byte, error) {
	type plain Inbox
	if v.Messages == nil {
		v.Messages = []Message{}
	}
	return json.Marshal(plain(v))
}

// Thread is one page of a thread. NextAfter is null on the last one.
type Thread struct {
	API       int       `json:"api"`
	ThreadID  string    `json:"thread_id"`
	Messages  []Message `json:"messages"`
	NextAfter *string   `json:"next_after"`
}

// MarshalJSON keeps empty collections in Thread non-null.
func (v Thread) MarshalJSON() ([]byte, error) {
	type plain Thread
	if v.Messages == nil {
		v.Messages = []Message{}
	}
	return json.Marshal(plain(v))
}

// SessionList is the machine's sessions. You is the caller's address, or null.
type SessionList struct {
	API      int       `json:"api"`
	You      *string   `json:"you"`
	Sessions []Session `json:"sessions"`
}

// MarshalJSON keeps empty collections in SessionList non-null.
func (v SessionList) MarshalJSON() ([]byte, error) {
	type plain SessionList
	if v.Sessions == nil {
		v.Sessions = []Session{}
	}
	return json.Marshal(plain(v))
}

// Session is one session in the list. Parent is an address.
type Session struct {
	Address      string  `json:"address"`
	Client       string  `json:"client"`
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Unnamed      bool    `json:"unnamed"`
	Title        string  `json:"title"`
	State        State   `json:"state"`
	Wake         bool    `json:"wake"`
	Headless     bool    `json:"headless"`
	Addressable  bool    `json:"addressable"`
	Ambiguous    bool    `json:"ambiguous"`
	Cwd          string  `json:"cwd"`
	Model        string  `json:"model"`
	Version      string  `json:"version"`
	PID          int     `json:"pid"`
	TmuxPane     string  `json:"tmux_pane"`
	Parent       *string `json:"parent"`
	LastActiveAt string  `json:"last_active_at"`
	EndedAt      *string `json:"ended_at"`

	// Peer ids, for the host report. Never sent.
	Peer       string `json:"-"`
	ParentPeer string `json:"-"`
}

// Status is the state of the hub itself.
type Status struct {
	API          int               `json:"api"`
	Version      string            `json:"version"`
	StartedAt    string            `json:"started_at"`
	Sessions     StatusSessions    `json:"sessions"`
	Formats      map[string]string `json:"formats"` // by client: ok, TextUnsupportedVersion or empty
	Updates      StatusUpdates     `json:"updates"`
	Web          StatusWeb         `json:"web"`
	ConfigError  string            `json:"config_error"`
	StorageError string            `json:"storage_error"`
}

// MarshalJSON keeps Formats in Status non-null.
func (v Status) MarshalJSON() ([]byte, error) {
	type plain Status
	if v.Formats == nil {
		v.Formats = map[string]string{}
	}
	return json.Marshal(plain(v))
}

type StatusSessions struct {
	Running int `json:"running"`
	Listed  int `json:"listed"`
}

// StatusUpdates has State off, current, installing, failed or unavailable.
type StatusUpdates struct {
	Auto          bool   `json:"auto"`
	State         string `json:"state"`
	Latest        string `json:"latest"`
	CheckedAt     string `json:"checked_at"`
	Reason        string `json:"reason"`
	FailedVersion string `json:"failed_version"`
	FailedReason  string `json:"failed_reason"`
}

// StatusWeb is about the report to the main hub.
type StatusWeb struct {
	List         bool    `json:"list"`
	State        string  `json:"state"`
	HubURL       string  `json:"hub_url"`
	HostID       string  `json:"host_id"`
	LastReportAt *string `json:"last_report_at"`
}

// Log is the machine's recent messages, newest last.
type Log struct {
	API      int       `json:"api"`
	Messages []Message `json:"messages"`
}

// MarshalJSON keeps empty collections in Log non-null.
func (v Log) MarshalJSON() ([]byte, error) {
	type plain Log
	if v.Messages == nil {
		v.Messages = []Message{}
	}
	return json.Marshal(plain(v))
}

// LaunchToken links the first session that presents it to the caller.
type LaunchToken struct {
	API       int    `json:"api"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}
