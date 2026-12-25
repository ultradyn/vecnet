package hub

import (
	"context"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/onboarding"
	"github.com/XertroV/vecnet/internal/store"
)

// SpillPreview exposes spillPreview to the external hub_test package.
var SpillPreview = spillPreview

// WaitNotifies blocks until every notification webhook started so far has
// finished (delivered, dropped or out of retries).
func (h *Hub) WaitNotifies() { h.notifyWG.Wait() }

// NotifyRoutesBusy is how many notification routes hold a slot.
func (h *Hub) NotifyRoutesBusy() int {
	h.notifyMu.Lock()
	defer h.notifyMu.Unlock()
	return len(h.notifyBusy)
}

// NewPreferences exposes newPreferences, including installed gated adapters,
// to the external hub_test package.
func NewPreferences(db *store.DB, cfg Config, now func() time.Time, installed ...string) (*Preferences, error) {
	return newPreferences(db, cfg, now, installed...)
}

// SubscriberCount reports the live preference subscriptions.
func (p *Preferences) SubscriberCount() int {
	p.subMu.Lock()
	defer p.subMu.Unlock()
	return len(p.subscribers)
}

// ReachQueued is the reachability of peerID that waits to be written, or "".
func (h *Hub) ReachQueued(peerID string) string {
	h.reachMu.Lock()
	defer h.reachMu.Unlock()
	return h.reachUnwritten[peerID].value
}

// OutcomesWaiting is how many outcomes wait for the next transaction that stores
// them.
func (h *Hub) OutcomesWaiting() int {
	h.outcomeMu.Lock()
	defer h.outcomeMu.Unlock()
	return len(h.outcomes)
}

// HoldReachWrites makes every reachability write wait until release runs.
func (h *Hub) HoldReachWrites() (release func()) {
	h.reachTurn <- struct{}{}
	return func() { <-h.reachTurn }
}

// OnboardReplay answers a repeated onboarding request from its receipt.
func (h *Hub) OnboardReplay(ctx context.Context, c auth.Caller, n onboarding.Normalized) (onboarding.SubmitResult, error) {
	return h.onboardReplay(ctx, c, n)
}

// RefreshHistoryRetentionStatus exposes refreshHistoryRetentionStatus to the
// external hub_test package.
func (h *Hub) RefreshHistoryRetentionStatus(ctx context.Context) error {
	return h.refreshHistoryRetentionStatus(ctx)
}

// HoldAvatarDecodes takes every place for an avatar decode until release runs.
func HoldAvatarDecodes() (release func(), err error) {
	return avatarDecodeSlot(context.Background(), smallAvatarDecode+1)
}
