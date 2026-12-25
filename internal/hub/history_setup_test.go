package hub_test

import (
	"context"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/onboarding"
)

// Cleanup deletes a processed setup message and its delivery. The status of the
// request that sent it must not turn into a failure then.
func TestCleanedUpSetupIsNotReportedAsFailed(t *testing.T) {
	e := historyEnv(t, func(c *hub.Config) { c.EventRetentionEnabled = true })
	ctx := context.Background()
	op := operatorCaller(t, e)
	res := mustOnboard(t, e, op, grokReq("setup-1", "Bot", fakeRoutineURL(t), fakeRoutineKey(t), "", true))
	historyExec(t, e, `UPDATE deliveries SET state='processed' WHERE dly_id=?`, res.Setup.DeliveryID)
	st, err := e.Hub.OnboardingStatus(ctx, op, "setup-1")
	if err != nil || st.Setup == nil || st.Setup.State != onboarding.SetupProcessed {
		t.Fatalf("before cleanup: %+v, %v", st.Setup, err)
	}
	for _, peer := range []string{res.PeerID, e.OperatorPeer} {
		tip, err := e.Hub.Log.Current(ctx, []string{peer})
		if err != nil {
			t.Fatal(err)
		}
		retentionAck(t, e.Hub, peer, "*", tip)
	}
	e.Now.Advance(400 * 24 * time.Hour)
	historyPolicy(t, e, 86400, true)
	historyNight(t, e)
	for range 4 {
		retentionRun(t, e.Hub)
		historySweep(t, e)
	}
	if n := count(t, e, `SELECT count(*) FROM messages WHERE msg_id=?`, res.Setup.MessageID); n != 0 {
		t.Fatalf("the setup message is still there (%d)", n)
	}
	st, err = e.Hub.OnboardingStatus(ctx, op, "setup-1")
	if err != nil || st.Setup != nil {
		t.Fatalf("after cleanup: %+v, %v; want no setup", st.Setup, err)
	}

	// A delivery that is gone for any other reason is still a failure.
	historyExec(t, e, `DELETE FROM message_history_locators WHERE msg_id=?`, res.Setup.MessageID)
	st, err = e.Hub.OnboardingStatus(ctx, op, "setup-1")
	if err != nil || st.Setup == nil || st.Setup.State != onboarding.SetupFailed {
		t.Fatalf("without a cleanup record: %+v, %v; want failed", st.Setup, err)
	}
}
