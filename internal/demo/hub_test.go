package demo

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestHubBroadcastDeliversToSubscribers(t *testing.T) {
	h := NewHub(1, 100, 30*time.Second)
	ch, unsubscribe := h.Subscribe(4)
	defer unsubscribe()

	h.Broadcast(Event{Kind: "position", Data: []byte(`{"seq":1}`)})

	select {
	case ev := <-ch:
		if ev.Kind != "position" || string(ev.Data) != `{"seq":1}` {
			t.Errorf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for broadcast")
	}

	stats := h.Stats()
	if stats.Subscribers != 1 || stats.Delivered != 1 || stats.DroppedDeliveries != 0 {
		t.Errorf("unexpected stats: %+v", stats)
	}
}

func TestHubDropsForSlowSubscriberWithoutBlocking(t *testing.T) {
	h := NewHub(1, 100, 30*time.Second)
	_, unsubscribe := h.Subscribe(1)
	defer unsubscribe()

	done := make(chan struct{})
	go func() {
		for i := 0; i < 10; i++ {
			h.Broadcast(Event{Kind: "position", Data: []byte(`{}`)})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Broadcast blocked on a slow subscriber")
	}

	stats := h.Stats()
	if stats.Delivered != 1 || stats.DroppedDeliveries != 9 {
		t.Errorf("delivered=%d dropped=%d, want 1/9", stats.Delivered, stats.DroppedDeliveries)
	}
}

func TestHubUnsubscribeStopsDelivery(t *testing.T) {
	h := NewHub(1, 100, 30*time.Second)
	_, unsubscribe := h.Subscribe(2)
	unsubscribe()

	h.Broadcast(Event{Kind: "position", Data: []byte(`{}`)})

	stats := h.Stats()
	if stats.Subscribers != 0 || stats.Delivered != 0 {
		t.Errorf("unexpected stats after unsubscribe: %+v", stats)
	}
}

func TestHubTriggerBurstIsSingleFlightAndRateCappedByWindow(t *testing.T) {
	h := NewHub(1, 100, 30*time.Second)
	now := time.Unix(1_700_000_000, 0)
	h.clock = func() time.Time { return now }

	until, err := h.TriggerBurst()
	if err != nil {
		t.Fatalf("first trigger: %v", err)
	}
	if !until.Equal(now.Add(30 * time.Second)) {
		t.Errorf("until = %v, want now+30s", until)
	}

	if _, err := h.TriggerBurst(); !errors.Is(err, ErrBurstActive) {
		t.Errorf("second trigger error = %v, want ErrBurstActive", err)
	}

	stats := h.Stats()
	if !stats.BurstActive || stats.BurstUntil == "" {
		t.Errorf("expected active burst in stats: %+v", stats)
	}

	now = now.Add(31 * time.Second)
	if stats := h.Stats(); stats.BurstActive {
		t.Errorf("burst should be over after its window: %+v", stats)
	}
	if _, err := h.TriggerBurst(); err != nil {
		t.Errorf("trigger after window: %v", err)
	}
}

func TestHubRunBaselineEmitsPositionEvents(t *testing.T) {
	h := NewHub(100, 100, time.Second) // 10ms interval to keep the test fast
	ch, unsubscribe := h.Subscribe(4)
	defer unsubscribe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.RunBaseline(ctx)

	select {
	case ev := <-ch:
		if ev.Kind != "position" {
			t.Fatalf("event kind = %q, want position", ev.Kind)
		}
		var payload map[string]any
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatalf("event data is not JSON: %v", err)
		}
		for _, field := range []string{"delivery_id", "seq", "lat", "lng", "speed_kmh", "ts"} {
			if _, ok := payload[field]; !ok {
				t.Errorf("position payload missing %q: %s", field, ev.Data)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for baseline event")
	}
}

func TestHubRunBurstEmitsOnlyDuringWindow(t *testing.T) {
	h := NewHub(1, 200, 40*time.Millisecond)
	h.clock = time.Now
	ch, unsubscribe := h.Subscribe(128)
	defer unsubscribe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.RunBurst(ctx)

	// No burst triggered: nothing should arrive.
	select {
	case ev := <-ch:
		t.Fatalf("received event before any burst: %+v", ev)
	case <-time.After(30 * time.Millisecond):
	}

	if _, err := h.TriggerBurst(); err != nil {
		t.Fatalf("trigger burst: %v", err)
	}

	received := 0
	deadline := time.After(2 * time.Second)
	for received < 3 {
		select {
		case <-ch:
			received++
		case <-deadline:
			t.Fatalf("burst emitted only %d events", received)
		}
	}
}
