package relay

import (
	"context"
	"database/sql"
	"log"
	"sync"
	"time"

	"screenlog-server/internal/store"
)

// Dispatcher retries relaying committed ciphertext segments to the configured
// destination (local/S3/Google Drive) with exponential backoff.
type Dispatcher struct {
	db        *sql.DB
	forwarder Forwarder
	baseDelay time.Duration
	maxDelay  time.Duration
	pollEvery time.Duration
	now       func() time.Time

	wakeCh chan struct{}
	mu     sync.Mutex
}

// NewDispatcher creates a background relay Dispatcher.
func NewDispatcher(db *sql.DB, fwd Forwarder) *Dispatcher {
	if fwd == nil {
		fwd = NoneForwarder{}
	}
	return &Dispatcher{
		db:        db,
		forwarder: fwd,
		baseDelay: 2 * time.Second,
		maxDelay:  5 * time.Minute,
		pollEvery: 30 * time.Second,
		now:       time.Now,
		wakeCh:    make(chan struct{}, 1),
	}
}

// Name returns the active relay destination name.
func (d *Dispatcher) Name() string {
	return d.forwarder.Name()
}

// Wake notifies the background loop that a new segment is ready to relay.
func (d *Dispatcher) Wake() {
	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
}

// ForwardOne attempts to relay a single segment immediately and records the outcome.
func (d *Dispatcher) ForwardOne(ctx context.Context, seg store.SegmentRow) (string, string) {
	if d.forwarder.Name() == "none" {
		return "staged", ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	nowMs := now.UnixMilli()
	rk, err := d.forwarder.Forward(ctx, seg.ToManifest(), seg.LocalPath)
	if err == nil {
		_ = store.UpdateSegmentRelayState(ctx, d.db, seg.SegmentID, "relayed", rk, "", seg.RelayAttempts+1, 0, nowMs, nowMs)
		return "relayed", rk
	}
	attempts := seg.RelayAttempts + 1
	if IsAuthError(err) {
		_ = store.UpdateSegmentRelayState(ctx, d.db, seg.SegmentID, "auth_paused", "", err.Error(), attempts, 0, 0, nowMs)
		log.Printf("relay paused for segment %s (auth required): %v", seg.SegmentID, err)
		return "auth_paused", ""
	}
	delay := d.backoff(attempts)
	nextMs := now.Add(delay).UnixMilli()
	_ = store.UpdateSegmentRelayState(ctx, d.db, seg.SegmentID, "relay_failed", "", err.Error(), attempts, nextMs, 0, nowMs)
	log.Printf("relay failed for segment %s (attempt %d, retry in %s): %v", seg.SegmentID, attempts, delay, err)
	return "relay_failed", ""
}

// ProcessDue attempts to relay all staged/failed segments whose backoff has elapsed.
func (d *Dispatcher) ProcessDue(ctx context.Context) int {
	if d.forwarder.Name() == "none" {
		return 0
	}
	segs, err := store.ListSegmentsDueForRelay(ctx, d.db, d.now().UnixMilli(), 20)
	if err != nil {
		return 0
	}
	relayed := 0
	for _, seg := range segs {
		if ctx.Err() != nil {
			break
		}
		state, _ := d.ForwardOne(ctx, seg)
		if state == "relayed" {
			relayed++
		}
	}
	return relayed
}

// Run loops until ctx is canceled.
func (d *Dispatcher) Run(ctx context.Context) {
	if d.forwarder.Name() == "none" {
		return
	}
	ticker := time.NewTicker(d.pollEvery)
	defer ticker.Stop()
	for {
		d.ProcessDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-d.wakeCh:
		case <-ticker.C:
		}
	}
}

func (d *Dispatcher) backoff(attempts int) time.Duration {
	delay := d.baseDelay
	for i := 1; i < attempts && delay < d.maxDelay; i++ {
		delay *= 2
	}
	if delay > d.maxDelay {
		delay = d.maxDelay
	}
	return delay
}
