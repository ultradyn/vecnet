package events

// StepParallel is how many subscriptions are served at once.
const StepParallel = stepParallel

// SlotHold is how long one being served keeps its slot.
const SlotHold = slotHold

// InFlight reports how many subscriptions are being served.
func (w *Worker) InFlight() int {
	w.flightMu.Lock()
	defer w.flightMu.Unlock()
	return len(w.flight)
}
