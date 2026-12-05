package wb

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Order is an FBS assembly order (GET /api/v3/orders/new, GET /api/v3/orders).
type Order struct {
	ID           int64    `json:"id"`
	WarehouseID  int64    `json:"warehouseId"`
	ChrtID       int64    `json:"chrtId"`
	NmID         int64    `json:"nmId"`
	Article      string   `json:"article"`
	Skus         []string `json:"skus"`
	RequiredMeta []string `json:"requiredMeta"`
	CargoType    int      `json:"cargoType"`
	CreatedAt    string   `json:"createdAt"`
	SupplyID     string   `json:"supplyId,omitempty"`
}

// Requires reports whether WB requires this metadata key (e.g. "sgtin").
func (o Order) Requires(key string) bool {
	for _, k := range o.RequiredMeta {
		if k == key {
			return true
		}
	}
	return false
}

// OrderStatus is one answer of POST /api/v3/orders/status.
type OrderStatus struct {
	ID             int64  `json:"id"`
	SupplierStatus string `json:"supplierStatus"`
	WbStatus       string `json:"wbStatus"`
}

// MetaDetail is one metadata key of an order. Value is null while unfilled.
type MetaDetail struct {
	Key      string  `json:"key"`
	Value    *string `json:"value"`
	Decision string  `json:"decision"`
}

// OrderMeta is one answer of POST /api/marketplace/v3/orders/meta.
type OrderMeta struct {
	ID          int64        `json:"id"`
	MetaDetails []MetaDetail `json:"metaDetails"`
}

// Value returns the filled value of a key ("" if empty).
func (m OrderMeta) Value(key string) string {
	for _, d := range m.MetaDetails {
		if d.Key == key && d.Value != nil {
			return *d.Value
		}
	}
	return ""
}

// Limits of the order methods.
const (
	MaxOrdersPerPage     = 1000
	MaxStatusesPerCall   = 1000
	MaxMetaPerCall       = 100
	MaxSupplyAddsPerCall = 100
)

// NewOrders returns all new (not yet taken) assembly orders. Read only.
func (c *Client) NewOrders(ctx context.Context) ([]Order, error) {
	var res struct {
		Orders []Order `json:"orders"`
	}
	err := c.do(ctx, c.market, http.MethodGet, "/api/v3/orders/new", nil, &res)
	return res.Orders, err
}

// Orders returns assembly orders created since `from` (all pages). Read only.
func (c *Client) Orders(ctx context.Context, from time.Time) ([]Order, error) {
	var all []Order
	next := int64(0)
	for page := 0; page < 100; page++ {
		q := url.Values{"limit": {strconv.Itoa(MaxOrdersPerPage)}, "next": {strconv.FormatInt(next, 10)}}
		if !from.IsZero() {
			q.Set("dateFrom", strconv.FormatInt(from.Unix(), 10))
		}
		var res struct {
			Next   int64   `json:"next"`
			Orders []Order `json:"orders"`
		}
		if err := c.do(ctx, c.market, http.MethodGet, "/api/v3/orders?"+q.Encode(), nil, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Orders...)
		if len(res.Orders) < MaxOrdersPerPage || res.Next == 0 || res.Next == next {
			return all, nil
		}
		next = res.Next
	}
	return all, nil
}

// OrderStatuses returns statuses of the given orders. Read only.
func (c *Client) OrderStatuses(ctx context.Context, ids []int64) ([]OrderStatus, error) {
	var out []OrderStatus
	for i := 0; i < len(ids); i += MaxStatusesPerCall {
		var res struct {
			Orders []OrderStatus `json:"orders"`
		}
		chunk := ids[i:min(i+MaxStatusesPerCall, len(ids))]
		if err := c.do(ctx, c.market, http.MethodPost, "/api/v3/orders/status", map[string]any{"orders": chunk}, &res); err != nil {
			return nil, err
		}
		out = append(out, res.Orders...)
	}
	return out, nil
}

// OrdersMeta returns metadata (sgtin and others) of the given orders. Read only.
func (c *Client) OrdersMeta(ctx context.Context, ids []int64) ([]OrderMeta, error) {
	var out []OrderMeta
	for i := 0; i < len(ids); i += MaxMetaPerCall {
		var res struct {
			Orders []OrderMeta `json:"orders"`
		}
		chunk := ids[i:min(i+MaxMetaPerCall, len(ids))]
		if err := c.do(ctx, c.market, http.MethodPost, "/api/marketplace/v3/orders/meta", map[string]any{"orders": chunk}, &res); err != nil {
			return nil, err
		}
		out = append(out, res.Orders...)
	}
	return out, nil
}

// CreateSupply creates a supply for orders of an allowed warehouse and returns its id.
func (c *Client) CreateSupply(ctx context.Context, warehouseID int64, name string) (string, error) {
	if err := c.checkWarehouse(warehouseID); err != nil {
		return "", err
	}
	var res struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, c.market, http.MethodPost, "/api/v3/supplies", map[string]any{"name": name}, &res); err != nil {
		return "", err
	}
	if res.ID == "" {
		return "", fmt.Errorf("WB создал поставку, но не вернул её id")
	}
	return res.ID, nil
}

// AddOrdersToSupply adds orders of one allowed warehouse to a supply
// (WB moves them from new to confirm).
func (c *Client) AddOrdersToSupply(ctx context.Context, warehouseID int64, supplyID string, orderIDs []int64) error {
	if err := c.checkWarehouse(warehouseID); err != nil {
		return err
	}
	if supplyID == "" || len(orderIDs) == 0 || len(orderIDs) > MaxSupplyAddsPerCall {
		return fmt.Errorf("AddOrdersToSupply: поставка %q, заданий %d (допустимо 1..%d)", supplyID, len(orderIDs), MaxSupplyAddsPerCall)
	}
	path := "/api/marketplace/v3/supplies/" + url.PathEscape(supplyID) + "/orders"
	return c.do(ctx, c.market, http.MethodPatch, path, map[string]any{"orders": orderIDs}, nil)
}

// SetSGTIN attaches a marking code (Честный знак) to an order of an allowed warehouse.
func (c *Client) SetSGTIN(ctx context.Context, warehouseID, orderID int64, code string) error {
	if err := c.checkWarehouse(warehouseID); err != nil {
		return err
	}
	if orderID <= 0 || code == "" {
		return fmt.Errorf("SetSGTIN: задание %d, пустой код", orderID)
	}
	path := "/api/v3/orders/" + strconv.FormatInt(orderID, 10) + "/meta/sgtin"
	return c.do(ctx, c.market, http.MethodPut, path, map[string]any{"sgtins": []string{code}}, nil)
}
