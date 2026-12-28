package capture

import (
	"sync"

	"screenlog-client/internal/contracts"
)

// pausePriority orders simultaneous pause causes from strongest to weakest.
var pausePriority = []contracts.PauseReason{
	contracts.PauseUser,
	contracts.PauseSleep,
	contracts.PauseLock,
	contracts.PauseDisplay,
	contracts.PauseExcluded,
}

// PauseState tracks multiple concurrent pause reasons so resuming from one
// event (e.g., screen unlock) never overrides another active pause (e.g., user
// manually paused recording).
type PauseState struct {
	mu      sync.RWMutex
	reasons map[contracts.PauseReason]bool
}

// NewPauseState creates an initially active (unpaused) PauseState.
func NewPauseState() *PauseState {
	return &PauseState{reasons: make(map[contracts.PauseReason]bool)}
}

// Set marks reason active or inactive and reports whether the effective
// paused status or effective reason changed.
func (p *PauseState) Set(reason contracts.PauseReason, active bool) (changed bool, paused bool, effective contracts.PauseReason) {
	if reason == contracts.PauseNone {
		return p.snapshotNoChange()
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	prev := p.effectiveLocked()
	if active {
		p.reasons[reason] = true
	} else {
		delete(p.reasons, reason)
	}
	next := p.effectiveLocked()
	return next != prev, next != contracts.PauseNone, next
}

// Effective returns the highest-priority active pause reason, or PauseNone.
func (p *PauseState) Effective() contracts.PauseReason {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.effectiveLocked()
}

// IsPaused reports whether any pause reason is currently active.
func (p *PauseState) IsPaused() bool {
	return p.Effective() != contracts.PauseNone
}

// ActiveReasons returns all currently active pause reasons in priority order.
func (p *PauseState) ActiveReasons() []contracts.PauseReason {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []contracts.PauseReason
	for _, r := range pausePriority {
		if p.reasons[r] {
			out = append(out, r)
		}
	}
	return out
}

func (p *PauseState) effectiveLocked() contracts.PauseReason {
	for _, r := range pausePriority {
		if p.reasons[r] {
			return r
		}
	}
	return contracts.PauseNone
}

func (p *PauseState) snapshotNoChange() (bool, bool, contracts.PauseReason) {
	eff := p.Effective()
	return false, eff != contracts.PauseNone, eff
}
