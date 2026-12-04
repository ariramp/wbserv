package status

import (
	"sort"
	"sync"
	"time"
)

// Info is static information about the running service.
type Info struct {
	Seller      string        `json:"seller,omitempty"`
	Warehouse   string        `json:"warehouse,omitempty"`
	WarehouseID int64         `json:"warehouseId"`
	StocksFile  string        `json:"stocksFile"`
	Interval    time.Duration `json:"interval"`
	StartedAt   time.Time     `json:"startedAt"`
	DryRun      bool          `json:"dryRun"`
}

// Alert is an active problem shown as a banner.
type Alert struct {
	Key     string    `json:"key"`
	Level   string    `json:"level"` // error | warning
	Message string    `json:"message"`
	Since   time.Time `json:"since"`
}

// Snapshot is everything the page and /api/status show.
type Snapshot struct {
	Info          Info       `json:"info"`
	Running       bool       `json:"running"`
	NextPassAt    *time.Time `json:"nextPassAt,omitempty"`
	LastSuccessAt *time.Time `json:"lastSuccessAt,omitempty"`
	Alerts        []Alert    `json:"alerts"`
	Last          *Report    `json:"last,omitempty"`
}

// Store is safe for concurrent use.
type Store struct {
	mu          sync.RWMutex
	info        Info
	running     bool
	next        time.Time
	lastSuccess time.Time
	alerts      map[string]Alert
	last        *Report
}

// NewStore creates a store.
func NewStore(info Info) *Store {
	if info.StartedAt.IsZero() {
		info.StartedAt = time.Now()
	}
	return &Store{info: info, alerts: map[string]Alert{}}
}

func (s *Store) SetSeller(name string) { s.mu.Lock(); s.info.Seller = name; s.mu.Unlock() }

func (s *Store) SetWarehouse(name string) { s.mu.Lock(); s.info.Warehouse = name; s.mu.Unlock() }

func (s *Store) SetRunning(v bool) { s.mu.Lock(); s.running = v; s.mu.Unlock() }

func (s *Store) SetNext(t time.Time) { s.mu.Lock(); s.next = t; s.mu.Unlock() }

// SetReport stores the result of a pass.
func (s *Store) SetReport(r *Report) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = r
	if r.Outcome == OutcomeOK || r.Outcome == OutcomePartial {
		s.lastSuccess = r.FinishedAt
	}
}

// SetAlert adds or updates an alert, keeping its original start time.
func (s *Store) SetAlert(key, level, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.alerts[key]
	if !ok {
		a = Alert{Key: key, Since: time.Now()}
	}
	a.Level, a.Message = level, msg
	s.alerts[key] = a
}

// ClearAlert removes an alert.
func (s *Store) ClearAlert(key string) { s.mu.Lock(); delete(s.alerts, key); s.mu.Unlock() }

// Snapshot returns a copy for rendering.
func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap := Snapshot{Info: s.info, Running: s.running, Last: s.last, Alerts: []Alert{}}
	if !s.next.IsZero() {
		t := s.next
		snap.NextPassAt = &t
	}
	if !s.lastSuccess.IsZero() {
		t := s.lastSuccess
		snap.LastSuccessAt = &t
	}
	for _, a := range s.alerts {
		snap.Alerts = append(snap.Alerts, a)
	}
	sort.Slice(snap.Alerts, func(i, j int) bool {
		if snap.Alerts[i].Level != snap.Alerts[j].Level {
			return snap.Alerts[i].Level == "error"
		}
		return snap.Alerts[i].Since.Before(snap.Alerts[j].Since)
	})
	return snap
}
