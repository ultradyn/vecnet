package cli

import (
	"context"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// The fixtures raise localInventoryBudget, so only this test notices a changed
// product value.
func TestLocalInventoryBudgetProductValue(t *testing.T) {
	if localInventoryBudgetProduct != 2*time.Second {
		t.Fatalf("localInventoryBudget is %s, want 2s", localInventoryBudgetProduct)
	}
}

// holdLocalInventory takes the inventory lock and returns its release.
func holdLocalInventory(t *testing.T, a *app) func() {
	t.Helper()
	dir, err := a.localRegistryDirectory(true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	unlock, err := localRegistryLock(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return unlock
}

// A test about anything but the limit must pass on a runner that needs longer
// than the product value for one update.
func TestLocalRegistryFixtureOutlastsProductBudget(t *testing.T) {
	a, _, _ := localRegistryFixture(t)
	unlock := holdLocalInventory(t, a)
	timer := time.AfterFunc(localInventoryBudgetProduct+100*time.Millisecond, unlock)
	defer timer.Stop()
	if _, err := a.observeLocalProject("v1", localRegistryNow()); err != nil {
		t.Fatalf("the product limit ended the update: %v", err)
	}
}

// The limit is the update's own: the caller's context has no deadline here.
// Logical time makes the wait exact on any runner.
func TestLocalInventoryHeldLockEndsAtBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, home := localRegistryFixture(t)
		defer holdLocalInventory(t, a)()
		setLocalInventoryBudget(t, localInventoryBudgetProduct)
		start := time.Now()
		_, err := a.observeLocalProject("v1", localRegistryNow())
		if elapsed := time.Since(start); elapsed != localInventoryBudgetProduct {
			t.Fatalf("the update ended after %s, want %s", elapsed, localInventoryBudgetProduct)
		}
		deadlineErrorsRequireLabel(t, err, context.DeadlineExceeded, "local inventory update")
		if _, err := os.Stat(localRegistryInventory(home)); !os.IsNotExist(err) {
			t.Fatalf("a timed-out update published the inventory: %v", err)
		}
	})
}
