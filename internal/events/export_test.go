package events

// StepParallel is how many subscriptions are served at once.
const StepParallel = stepParallel

// SlotHold is how long one being served keeps its slot.
const SlotHold = slotHold

// RoundAfter is the order in which Run serves subs after it has served last.
var RoundAfter = roundAfter

// InFlight reports how many subscriptions are being served.
func (w *Worker) InFlight() int {
	w.flightMu.Lock()
	defer w.flightMu.Unlock()
	return len(w.flight)
}
