package syncer

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ariramp/wbserv/internal/catalog"
	"github.com/ariramp/wbserv/internal/orders"
	"github.com/ariramp/wbserv/internal/status"
	"github.com/ariramp/wbserv/internal/stockfile"
	"github.com/ariramp/wbserv/internal/wb"
)

// Marker handles marked orders after the stocks of all warehouses are sent.
type Marker interface {
	Pass(ctx context.Context, snap *orders.Snapshot, ordersErr error, cat *catalog.Catalog)
}

// GroupOptions are shared by all warehouses.
type GroupOptions struct {
	StocksFile     string
	Settle         time.Duration
	FilePolicy     stockfile.Policy
	OrdersLookback time.Duration
}

// Group runs one pass for all managed warehouses: the file, the catalog and
// the orders are read once, then every warehouse is synced with its part of
// the file minus its own active orders, then marked orders are handled.
type Group struct {
	opt     GroupOptions
	wb      *wb.Client
	list    []*Syncer
	marker  Marker
	log     *slog.Logger
	trigger chan struct{}
	catalog *catalog.Catalog
}

// NewGroup builds a group. marker may be nil.
func NewGroup(opt GroupOptions, client *wb.Client, list []*Syncer, marker Marker, log *slog.Logger) *Group {
	return &Group{opt: opt, wb: client, list: list, marker: marker, log: log, trigger: make(chan struct{}, 1)}
}

// Syncers returns the per-warehouse syncers.
func (g *Group) Syncers() []*Syncer { return g.list }

// Confirm approves a held-back mass change on every warehouse.
func (g *Group) Confirm() {
	for _, s := range g.list {
		s.Confirm()
	}
}

// Trigger starts a pass now (if one is not running).
func (g *Group) Trigger() {
	select {
	case g.trigger <- struct{}{}:
	default:
	}
}

// Run makes a pass every interval until ctx is done; passes never overlap.
func (g *Group) Run(ctx context.Context, interval time.Duration) {
	for {
		start := time.Now()
		g.RunPass(ctx)
		next := start.Add(interval)
		for _, s := range g.list {
			s.store.SetNext(next)
		}
		select {
		case <-ctx.Done():
			return
		case <-g.trigger:
		case <-time.After(time.Until(next)):
		}
	}
}

// RunPass makes one pass over all warehouses and returns their reports.
func (g *Group) RunPass(ctx context.Context) []*status.Report {
	f, ferr := stockfile.Read(g.opt.StocksFile, g.opt.Settle, g.opt.FilePolicy)
	snap, oerr := orders.Load(ctx, g.wb, g.opt.OrdersLookback)
	if oerr != nil {
		g.log.Error("сборочные задания не прочитаны", "error", oerr)
	}

	in := &passInput{file: f, fileErr: ferr, sole: len(g.list) == 1, orders: snap, ordersErr: oerr}
	known := map[string]bool{}
	for _, s := range g.list {
		known[s.opt.WarehouseName] = true
	}
	if ferr == nil && f.Warehouses != nil {
		var unknown []string
		for _, n := range f.WarehouseNames() {
			if !known[n] {
				unknown = append(unknown, fmt.Sprintf("«%s» (%d строк)", n, f.Warehouses[n].DataRows))
			}
		}
		if len(unknown) > 0 {
			g.log.Warn("в выгрузке есть склады, которых нет в WB_WAREHOUSES — их строки не используются", "warehouses", strings.Join(unknown, ", "))
		}
	}

	reps := make([]*status.Report, len(g.list))
	for i, s := range g.list {
		one := *in
		if i == 0 && ferr == nil && f.Warehouses != nil {
			one.extra = f.Issues // rows without a warehouse: shown once
		}
		s.in = &one
		if g.catalog != nil && (s.catalog == nil || g.catalog.LoadedAt.After(s.catalog.LoadedAt)) {
			s.catalog = g.catalog
		}
		reps[i] = s.RunPass(ctx)
		if s.catalog != nil && (g.catalog == nil || s.catalog.LoadedAt.After(g.catalog.LoadedAt)) {
			g.catalog = s.catalog
		}
	}

	if g.marker != nil {
		if g.catalog == nil { // the file was unusable everywhere: marking still has to work
			if cat, err := catalog.Load(ctx, g.wb); err == nil {
				g.catalog = cat
			} else {
				g.log.Error("каталог WB не загружен", "error", err)
			}
		}
		g.marker.Pass(ctx, snap, oerr, g.catalog)
	}
	return reps
}
