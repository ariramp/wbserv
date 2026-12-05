// Package orders reads FBS assembly orders and their statuses (read only)
// and decides which of them still hold goods on the warehouse shelf.
//
// Rule from the customer: the export already lacks what has left the
// warehouse, and a cancelled item stays on the shelf and sells again. So an
// order reserves stock only while it is new or confirm (being assembled) and
// not cancelled by anybody. complete (handed over) and cancelled orders do
// not reserve anything.
package orders

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ariramp/wbserv/internal/wb"
)

// Source is the part of the WB client this package needs.
type Source interface {
	NewOrders(ctx context.Context) ([]wb.Order, error)
	Orders(ctx context.Context, from time.Time) ([]wb.Order, error)
	OrderStatuses(ctx context.Context, ids []int64) ([]wb.OrderStatus, error)
}

// Snapshot is what WB knows about orders at one moment.
type Snapshot struct {
	LoadedAt time.Time
	Orders   []wb.Order // new and recent orders, by id
	Status   map[int64]wb.OrderStatus
}

// Load reads new orders, orders since now-lookback and the statuses of all of them.
func Load(ctx context.Context, src Source, lookback time.Duration) (*Snapshot, error) {
	fresh, err := src.NewOrders(ctx)
	if err != nil {
		return nil, fmt.Errorf("новые сборочные задания: %w", err)
	}
	var from time.Time
	if lookback > 0 {
		from = time.Now().Add(-lookback)
	}
	recent, err := src.Orders(ctx, from)
	if err != nil {
		return nil, fmt.Errorf("список сборочных заданий: %w", err)
	}
	byID := map[int64]wb.Order{}
	for _, o := range append(recent, fresh...) { // /orders/new has requiredMeta: it wins
		byID[o.ID] = o
	}
	snap := &Snapshot{LoadedAt: time.Now(), Status: map[int64]wb.OrderStatus{}}
	ids := make([]int64, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		snap.Orders = append(snap.Orders, byID[id])
	}
	if len(ids) > 0 {
		st, err := src.OrderStatuses(ctx, ids)
		if err != nil {
			return nil, fmt.Errorf("статусы сборочных заданий: %w", err)
		}
		for _, s := range st {
			snap.Status[s.ID] = s
		}
	}
	return snap, nil
}

// Cancelled: any cancellation by the seller, the buyer or WB.
func Cancelled(s wb.OrderStatus) bool {
	for _, v := range []string{s.SupplierStatus, s.WbStatus} {
		v = strings.ToLower(v)
		if strings.Contains(v, "cancel") || strings.Contains(v, "declined") {
			return true
		}
	}
	return false
}

// Active: the goods of the order are still on the shelf (new or confirm, not cancelled).
func Active(s wb.OrderStatus) bool {
	if Cancelled(s) {
		return false
	}
	return s.SupplierStatus == "new" || s.SupplierStatus == "confirm"
}

// Reserved counts active orders of one warehouse per size (chrtId).
// Orders without a status are counted too: it is safer to hold one item
// back than to sell what is already promised.
func (s *Snapshot) Reserved(warehouseID int64) map[int64]int {
	out := map[int64]int{}
	for id, list := range s.ActiveByChrt(warehouseID) {
		out[id] = len(list)
	}
	return out
}

// ActiveByChrt lists ids of active orders of one warehouse per size
// (chrtId 0: WB did not say which size).
func (s *Snapshot) ActiveByChrt(warehouseID int64) map[int64][]int64 {
	out := map[int64][]int64{}
	for _, o := range s.Orders {
		if o.WarehouseID != warehouseID {
			continue
		}
		if st, ok := s.Status[o.ID]; ok && !Active(st) {
			continue
		}
		out[o.ChrtID] = append(out[o.ChrtID], o.ID)
	}
	return out
}

// Count returns orders of a warehouse by state, for the page.
func (s *Snapshot) Count(warehouseID int64) (active, other int) {
	for _, o := range s.Orders {
		if o.WarehouseID != warehouseID {
			continue
		}
		if st, ok := s.Status[o.ID]; !ok || Active(st) {
			active++
		} else {
			other++
		}
	}
	return active, other
}
