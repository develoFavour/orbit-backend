package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// ErrBurstActive is returned when a burst is already running. Only one burst
// may run at a time so the public demo's egress stays inside its budget.
var ErrBurstActive = errors.New("a burst is already running")

// Event is one item to push to every SSE subscriber.
type Event struct {
	Kind string
	Data []byte
}

// Hub fans simulated telemetry events out to SSE subscribers. Events are
// dropped for a subscriber whose buffer is full: a slow client must never slow
// the generator or grow memory without bound.
type Hub struct {
	mu   sync.Mutex
	subs map[chan Event]struct{}

	baselineRate float64
	burstRate    float64
	burstWindow  time.Duration
	clock        func() time.Time

	burstUntilNanos atomic.Int64
	burstSignal     chan struct{}
	emitted         atomic.Uint64
	dropped         atomic.Uint64
	delivered       atomic.Uint64
	seq             atomic.Uint64

	lastBurstEnd time.Time // guarded by mu
}

// NewHub creates a hub that emits at baselineRate events/s, and at burstRate
// events/s for burstWindow when a burst is triggered.
func NewHub(baselineRate, burstRate float64, burstWindow time.Duration) *Hub {
	if baselineRate <= 0 {
		baselineRate = 1
	}
	if burstRate <= 0 {
		burstRate = 100
	}
	if burstWindow <= 0 {
		burstWindow = 30 * time.Second
	}
	return &Hub{
		subs:         make(map[chan Event]struct{}),
		baselineRate: baselineRate,
		burstRate:    burstRate,
		burstWindow:  burstWindow,
		clock:        time.Now,
		burstSignal:  make(chan struct{}, 1),
	}
}

// Subscribe registers a subscriber with a buffered channel and returns an
// unsubscribe function.
func (h *Hub) Subscribe(buffer int) (<-chan Event, func()) {
	if buffer < 1 {
		buffer = 1
	}
	ch := make(chan Event, buffer)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			h.mu.Unlock()
		})
	}
}

// Broadcast sends ev to every current subscriber without blocking.
func (h *Hub) Broadcast(ev Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
			h.delivered.Add(1)
		default:
			h.dropped.Add(1)
		}
	}
}

// TriggerBurst starts a burst window unless one is already running.
func (h *Hub) TriggerBurst() (time.Time, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := h.clock()
	if now.Before(h.lastBurstEnd) {
		return h.lastBurstEnd, ErrBurstActive
	}

	until := now.Add(h.burstWindow)
	h.lastBurstEnd = until
	h.burstUntilNanos.Store(until.UnixNano())

	select {
	case h.burstSignal <- struct{}{}:
	default:
	}
	return until, nil
}

// RunBaseline emits one simulated position event per baseline interval until
// ctx is cancelled.
func (h *Hub) RunBaseline(ctx context.Context) {
	interval := time.Duration(float64(time.Second) / h.baselineRate)
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			h.emit(now)
		}
	}
}

// RunBurst sleeps until a burst is triggered, then emits events at the burst
// rate until the window ends. Outside a burst it uses no CPU.
func (h *Hub) RunBurst(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.burstSignal:
		}

		until := time.Unix(0, h.burstUntilNanos.Load())
		interval := time.Duration(float64(time.Second) / h.burstRate)
		if interval <= 0 {
			interval = time.Millisecond
		}
		ticker := time.NewTicker(interval)

		// The baseline ticker still runs during the burst; that overlap is
		// negligible (1 event/s on top of 100 events/s).
		for {
			select {
			case <-ctx.Done():
				ticker.Stop()
				return
			case now := <-ticker.C:
				if !now.Before(until) {
					ticker.Stop()
					goto nextBurst
				}
				h.emit(now)
			}
		}
	nextBurst:
	}
}

func (h *Hub) emit(now time.Time) {
	seq := h.seq.Add(1)
	h.emitted.Add(1)

	// Deterministic wiggle around Lagos so stub payloads look like positions.
	lat := 6.5244 + 0.01*math.Sin(float64(seq)/7)
	lng := 3.3792 + 0.01*math.Cos(float64(seq)/5)

	payload, err := json.Marshal(struct {
		DeliveryID string  `json:"delivery_id"`
		Seq        uint64  `json:"seq"`
		Lat        float64 `json:"lat"`
		Lng        float64 `json:"lng"`
		SpeedKmh   float64 `json:"speed_kmh"`
		Timestamp  string  `json:"ts"`
	}{
		DeliveryID: fmt.Sprintf("demo-%d", seq%5+1),
		Seq:        seq,
		Lat:        math.Round(lat*1e5) / 1e5,
		Lng:        math.Round(lng*1e5) / 1e5,
		SpeedKmh:   math.Round((28+10*math.Sin(float64(seq)/3))*10) / 10,
		Timestamp:  now.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return
	}

	h.Broadcast(Event{Kind: "position", Data: payload})
}

// HubStats is a snapshot for /demo/info.
type HubStats struct {
	Subscribers           int     `json:"subscribers"`
	Emitted               uint64  `json:"emitted"`
	Delivered             uint64  `json:"delivered"`
	DroppedDeliveries     uint64  `json:"dropped_deliveries"`
	BaselineRatePerSecond float64 `json:"baseline_rate_per_second"`
	BurstRatePerSecond    float64 `json:"burst_rate_per_second"`
	BurstActive           bool    `json:"burst_active"`
	BurstUntil            string  `json:"burst_until,omitempty"`
}

// Stats returns a snapshot of hub counters.
func (h *Hub) Stats() HubStats {
	now := h.clock()
	untilNanos := h.burstUntilNanos.Load()
	active := now.UnixNano() < untilNanos

	stats := HubStats{
		Emitted:               h.emitted.Load(),
		Delivered:             h.delivered.Load(),
		DroppedDeliveries:     h.dropped.Load(),
		BaselineRatePerSecond: h.baselineRate,
		BurstRatePerSecond:    h.burstRate,
		BurstActive:           active,
	}

	h.mu.Lock()
	stats.Subscribers = len(h.subs)
	h.mu.Unlock()

	if active {
		stats.BurstUntil = time.Unix(0, untilNanos).UTC().Format(time.RFC3339)
	}
	return stats
}
