//go:build !linux

package clientproc

import (
	"context"
	"errors"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
)

// The declarations are those of the _linux.go files. No process is known here.

var (
	ErrFormat = errors.New(localapi.TextUnsupportedVersion)

	errNeedsLinux = errors.New(localapi.TextNeedsLinux)
)

type ID struct {
	PID         int
	Start, Boot string
}

type Tree struct {
	Root  string
	Clock func() int64
}

type Candidate struct {
	PID    int
	Client string
}

type ClaudeRow struct {
	SessionID, Cwd, Status, Version, Name, Tmux string
	Updated                                     time.Time
}

func System() Tree { return Tree{} }

func (id ID) Key() string { return "" }

func (t Tree) ID(int) (ID, bool)                             { return ID{}, false }
func (t Tree) Alive(ID) bool                                 { return false }
func (t Tree) Now() int64                                    { return 0 }
func (t Tree) Parent(int) int                                { return 0 }
func (t Tree) Client(int) string                             { return "" }
func (t Tree) Candidates() ([]Candidate, error)              { return nil, errNeedsLinux }
func (t Tree) Env(int, ...string) (map[string]string, bool)  { return nil, false }
func (t Tree) Nearest(int, ...string) (ID, string, bool)     { return ID{}, "", false }
func (t Tree) NoClient(int) bool                             { return false }
func (t Tree) WaitExit(context.Context, ID) error            { return errNeedsLinux }
func (t Tree) StdoutIsTerminal(int) bool                     { return false }
func (t Tree) HasServer(int) bool                            { return true }
func (t Tree) Namespaces(int) int                            { return 0 }
func (t Tree) ClaudeRow(string, ID) (ClaudeRow, error)       { return ClaudeRow{}, errNeedsLinux }
func (t Tree) AgyConversation(int) (id, dir string, ok bool) { return "", "", false }
func (t Tree) argv(int) ([]string, error)                    { return nil, errNeedsLinux }

func ClaudeState(string) localapi.State { return localapi.StateUnknown }
