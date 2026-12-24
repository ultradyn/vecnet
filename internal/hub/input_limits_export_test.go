package hub

import (
	"context"

	"github.com/XertroV/vecnet/internal/auth"
)

// SendUnchecked stores raw without Send's checks, as a hub without the input
// limits did. Stored bodies are immutable, so a test cannot edit one instead.
func (h *Hub) SendUnchecked(ctx context.Context, c auth.Caller, raw []byte) (*SendResponse, error) {
	req, err := decodeSendRequest(raw)
	if err != nil {
		return nil, err
	}
	sha, err := canonicalSHA256(raw)
	if err != nil {
		return nil, err
	}
	resp, _, err := h.sendAs(ctx, actor{caller: &c}, "http_send", req, sha)
	return resp, err
}

// JSONEqual is jsonEqual.
var JSONEqual = jsonEqual
