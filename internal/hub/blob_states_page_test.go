package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
)

// A page of ordinary deliveries has no blob state to add, so reading one must
// not decode every message in it.
func TestProjectEventBlobStatesSkipsPlainDeliveries(t *testing.T) {
	text := strings.Repeat("an ordinary line that mentions \"blob_id\" in quotes\n", 50)
	events := make([]envelope.Event, 200)
	for i := range events {
		data, err := json.Marshal(envelope.Delivery{
			DeliveryID: fmt.Sprint("dly_", i),
			Message:    envelope.Message{Content: envelope.Content{Text: text}, Metadata: map[string]any{"n": i}},
		})
		if err != nil {
			t.Fatal(err)
		}
		events[i] = envelope.Event{Type: "delivery", Data: data}
	}
	h := &Hub{}
	allocs := testing.AllocsPerRun(5, func() {
		if _, err := h.ProjectEventBlobStates(context.Background(), auth.Caller{}, events); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > float64(len(events)) {
		t.Fatalf("%.0f allocations for %d deliveries without a remote blob", allocs, len(events))
	}
}
