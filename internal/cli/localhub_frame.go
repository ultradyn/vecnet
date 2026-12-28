package cli

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/XertroV/vecnet/internal/localapi"
)

// localMaxNotices is how many notices one hook run prints.
const localMaxNotices = 5

// localText is what one hook run says.
type localText struct {
	notices, messages []string // lines
	cut, respaced     []string // ids of messages
	more              int      // messages that are left over
	ask               bool     // for a vecnet_wait
}

// with adds m with the first runes of its text.
func (x localText) with(m localapi.Message, runes int) localText {
	id, cut := hookSafeID(m.MessageID), ""
	if m.Truncated {
		cut = " cut=true"
		x.cut = append(x.cut, id)
	} else if localRespaced(m.Text) {
		x.respaced = append(x.respaced, id)
	}
	x.messages = append(x.messages, "msg="+id+" from="+localSafeAddress(m.From)+` name="`+inert(peerName(m.FromName), peerNameRunes)+`"`+
		cut+` text="`+inert(m.Text, runes)+`"`)
	x.more--
	return x
}

// localRespaced reports whether inert changes white space inside text.
func localRespaced(text string) bool {
	return strings.TrimSpace(text) != strings.Join(strings.Fields(text), " ")
}

func (x localText) String() string {
	lines := slices.Clone(x.notices)
	if len(x.messages) > 0 {
		lines = append(lines, localapi.TextHookHeader(len(x.messages)), localapi.TextFrameOpen)
		lines = append(lines, x.messages...)
		lines = append(lines, localapi.TextFrameClose)
		for _, id := range x.cut {
			lines = append(lines, localapi.TextCut(id))
		}
		for _, id := range x.respaced {
			lines = append(lines, localapi.TextSpacing(id))
		}
		if x.more > 0 {
			lines = append(lines, localapi.TextMore(x.more))
		}
	}
	if x.ask {
		lines = append(lines, localapi.TextAskWait)
	}
	return strings.Join(lines, "\n")
}

// localFrame returns what a hook prints for r, at most hookPipeAtomicBytes, and
// the report of it. Both are empty when there is nothing to print. A message that
// does not fit, with the line about its spacing, waits for a later run, unless it
// is the first one: that one is cut. Notices get only the room that the messages
// leave, because a message that had to wait for them would not wake its session
// again. The request for a wait comes before them: only the first stop of a turn
// has it.
func localFrame(client, event string, r localapi.HookResponse) ([]byte, localapi.ShownRequest) {
	name := map[string]string{"prompt": "user-prompt", "tool": "post-tool"}[event]
	atStop := client == localapi.ClientAgy && event == "stop"
	if name == "" && !atStop {
		return nil, localapi.ShownRequest{}
	}
	encode := func(x localText) []byte {
		switch {
		case atStop:
			return agyStopOutput(x.String())
		case client == localapi.ClientAgy:
			return agyHookOutput(x.String())
		}
		return hookOutput(name, x.String())
	}
	fits := func(x localText) bool { return len(encode(x)) <= hookPipeAtomicBytes }

	x := localText{more: r.More + len(r.Messages)}
	shown := localapi.ShownRequest{Peer: r.Peer, Lease: r.Lease}
	for i, m := range r.Messages {
		next := x.with(m, math.MaxInt)
		if !fits(next) {
			if i > 0 {
				break
			}
			m.Truncated = true
			next = x.with(m, sort.Search(len(m.Text), func(n int) bool { return !fits(x.with(m, n+1)) }))
		}
		x = next
		shown.Items = append(shown.Items, localapi.ShownItem{DeliveryID: m.DeliveryID, Full: !m.Truncated})
	}
	if next := x; atStop && r.AskWait {
		if next.ask = true; fits(next) {
			x = next
		}
	}
	for _, n := range r.Notices {
		next := x
		next.notices = append(next.notices, oneLine(n.Text))
		if len(next.notices) <= localMaxNotices && fits(next) {
			x = next
			shown.Notices = append(shown.Notices, n.ID)
		}
	}
	if len(x.messages)+len(x.notices) == 0 && !x.ask {
		return nil, localapi.ShownRequest{}
	}
	return encode(x), shown
}

// agyStopOutput makes agy go on with the turn that it was about to end. The model
// gets reason as a system message. inert has escaped it already, as in agyHookOutput.
func agyStopOutput(reason string) []byte {
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}{"continue", reason})
	return raw.Bytes()
}

// localSafeAddress is hookSafeID for an address, which can have a ':'.
func localSafeAddress(s string) string {
	client, id, _ := strings.Cut(s, ":")
	if s == localapi.ClientTerminal || hookKind.MatchString(client) && localapi.ValidSessionID(id) {
		return s
	}
	return "-"
}
