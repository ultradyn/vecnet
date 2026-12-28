package localapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ErrDown means that the hub gave no answer. The error that wraps it also
// wraps the cause, so a caller can tell a failed dial from a lost answer.
var ErrDown = errors.New("the local hub is not running")

// ErrUnsure means that the hub may have stored a message, but did not say so.
var ErrUnsure = errors.New(TextSendUnsure)

// Client sends requests to the local hub over its socket.
type Client struct {
	credential string
	hc         *http.Client
}

// Dial reads the credential and builds a client. Call it for every request
// from a long-lived process: the credential may have been replaced.
func Dial(p Paths) (*Client, error) {
	raw, err := os.ReadFile(p.Credential)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, down(err)
	}
	if err != nil {
		return nil, err
	}
	credential := strings.TrimSpace(string(raw))
	if !headerValue(credential) {
		return nil, fmt.Errorf("%s is damaged. Delete it, then run: vecnet local enable --write", p.Credential)
	}
	return &Client{
		credential: credential,
		hc: &http.Client{
			Transport: &http.Transport{
				Proxy: nil, // the credential and messages stay on the machine
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", p.Socket)
				},
				DisableKeepAlives: true, // nothing closes an idle connection of a dropped client
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// headerValue reports whether net/http sends s as a header. If it does not, its
// error looks like that of a hub that is down.
func headerValue(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f })
}

// Do sends in as JSON, unless it is nil, and decodes the answer into out,
// unless that is nil. It sets no time limit of its own. The error is an
// *Error, wraps ErrDown, or is the context's; any other means that the request
// was not sent.
func (c *Client) Do(ctx context.Context, method, path string, caller Caller, in, out any) error {
	if !headerValue(string(caller)) {
		return errors.New(TextCallerUnknown)
	}
	var body io.Reader
	if in != nil {
		var raw bytes.Buffer
		enc := json.NewEncoder(&raw)
		enc.SetEscapeHTML(false) // six bytes for each < > & would take a long text over the hub's limit
		if err := enc.Encode(in); err != nil {
			return err
		}
		body = bytes.NewReader(bytes.TrimSuffix(raw.Bytes(), []byte("\n")))
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://vecnet-local"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.credential)
	req.Header.Set(HeaderAPI, strconv.Itoa(API))
	if caller != CallerNone {
		req.Header.Set(HeaderCaller, string(caller))
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return lost(ctx, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return lost(ctx, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return refusal(resp.StatusCode, raw)
	}
	if out == nil {
		return nil
	}
	if len(raw) == 0 {
		return down(errors.New("empty answer"))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Status: resp.StatusCode, Message: "cannot read the answer: " + err.Error()}
	}
	return nil
}

// Store sends a message: in is a SendRequest for /send or a ReplyRequest for
// /reply. When the hub may have it but does not say that it is stored, Store
// asks once more, and the key in the request keeps the hub from storing it twice.
// A hub that restarts does not listen for a moment, so the second attempt waits
// for one. Each attempt may take limit. If that does not help, the error is
// ErrUnsure; any other means that nothing was stored.
func Store(ctx context.Context, p Paths, limit time.Duration, path string, caller Caller, in any) (SendResponse, error) {
	try := func(ctx context.Context) (sent SendResponse, err error) {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		c, err := Dial(p)
		if err == nil {
			err = c.Do(ctx, http.MethodPost, path, caller, in, &sent)
		}
		return sent, err
	}
	sent, err := try(ctx)
	if err == nil && sent.Stored || err != nil && !mayBeDone(err) {
		return sent, err
	}
	again, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		sent, err = try(again)
		if !notSent(err) || again.Err() != nil {
			break
		}
		select {
		case <-again.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err != nil || !sent.Stored {
		return SendResponse{}, ErrUnsure
	}
	return sent, nil
}

// notSent reports whether err means that no hub got the request.
func notSent(err error) bool {
	var broken *net.OpError
	return errors.Is(err, fs.ErrNotExist) || errors.As(err, &broken) && broken.Op == "dial"
}

// mayBeDone reports whether the hub may have done what a request asked for,
// although it ended with err.
func mayBeDone(err error) bool {
	if notSent(err) {
		return false
	}
	var answered *Error
	if errors.As(err, &answered) {
		return answered.Status < 300 // done, but the answer cannot be read
	}
	return errors.Is(err, ErrDown) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// refusal reads the error envelope. An answer without one and without a body,
// or a bare 502, did not come from a working hub.
func refusal(status int, raw []byte) error {
	var wire struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &wire)
	e := &Error{Status: status, Code: wire.Error.Code, Message: wire.Error.Message, Details: wire.Error.Details}
	if e.Code == "" && (len(raw) == 0 || status == http.StatusBadGateway) {
		return down(fmt.Errorf("status %d without a reason", status))
	}
	if e.Message == "" {
		e.Message = http.StatusText(status)
	}
	return e
}

// lost is the error for a request that got no whole answer.
func lost(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // without the made-up base URL
	}
	return down(err)
}

func down(cause error) error { return fmt.Errorf("%w: %w", ErrDown, cause) }
