package status

import "sync"

// Board is the whole status page: one Store per warehouse and the marking report.
type Board struct {
	Stores []*Store

	mu      sync.RWMutex
	marking *MarkingReport
}

// BoardSnapshot is what the page and /api/status show.
type BoardSnapshot struct {
	Warehouses []Snapshot     `json:"warehouses"`
	Marking    *MarkingReport `json:"marking,omitempty"`
}

// SetMarking stores the marking report of the last pass.
func (b *Board) SetMarking(r *MarkingReport) { b.mu.Lock(); b.marking = r; b.mu.Unlock() }

// Marking returns the last marking report.
func (b *Board) Marking() *MarkingReport { b.mu.RLock(); defer b.mu.RUnlock(); return b.marking }

// Snapshot returns a copy for rendering.
func (b *Board) Snapshot() BoardSnapshot {
	out := BoardSnapshot{Marking: b.Marking()}
	for _, s := range b.Stores {
		out.Warehouses = append(out.Warehouses, s.Snapshot())
	}
	return out
}
