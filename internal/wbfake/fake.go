// Package wbfake is an in-memory imitation of the WB endpoints the service
// uses. It behaves like the training sandbox (1 request per interval on the
// marketplace API, 429 with X-Ratelimit-* headers, duplicated sizes in stock
// reads) and can be told to reject or silently ignore particular sizes.
// Used by tests and by cmd/fakewb for an offline demo.
package wbfake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ariramp/wbserv/internal/wb"
)

// Call is one received request.
type Call struct {
	Method string
	Path   string
	Body   string
	Status int
}

// Server is the fake. Lock-free fields must be set before serving.
type Server struct {
	Token      string
	Seller     wb.SellerInfo
	Warehouses []wb.Warehouse
	Cards      []wb.Card

	// MinInterval between marketplace requests; faster ones get 429.
	MinInterval time.Duration

	mu          sync.Mutex
	stocks      map[int64]map[int64]int // warehouse -> chrtID -> amount
	known       map[int64]bool
	multi       map[int64]bool // sizes with several barcodes: reads return them twice
	lastMarket  time.Time
	force429    int
	rejectNamed map[int64]string
	rejectAnon  map[int64]bool
	silent      map[int64]bool
	calls       []Call
	orders      []*FakeOrder
	supplies    map[string][]int64
	badCodes    map[string]bool // attached, but WB marks them invalid
	dropSgtin   map[int64]bool  // PUT answers 204, the code is not stored
}

// RejectCode: the code is attached, but WB marks it invalid (decision=invalid).
func (s *Server) RejectCode(code string) { s.mu.Lock(); s.badCodes[code] = true; s.mu.Unlock() }

// DropSgtin: PUT sgtin for the order answers 204 but stores nothing.
func (s *Server) DropSgtin(orderID int64) { s.mu.Lock(); s.dropSgtin[orderID] = true; s.mu.Unlock() }

// FakeOrder is an assembly order with its statuses and attached code.
type FakeOrder struct {
	wb.Order
	Supplier string // new | confirm | complete | cancel
	WbStatus string // waiting | sorted | canceled | canceled_by_client ...
	Sgtin    string
}

// AddOrder adds an assembly order.
func (s *Server) AddOrder(o wb.Order, supplier, wbStatus string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orders = append(s.orders, &FakeOrder{Order: o, Supplier: supplier, WbStatus: wbStatus})
}

// Order returns a copy of an order.
func (s *Server) Order(id int64) FakeOrder {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.orders {
		if o.ID == id {
			return *o
		}
	}
	return FakeOrder{}
}

// SetOrderStatus changes statuses, as WB or the buyer would.
func (s *Server) SetOrderStatus(id int64, supplier, wbStatus string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.orders {
		if o.ID == id {
			o.Supplier, o.WbStatus = supplier, wbStatus
		}
	}
}

// Supplies returns supply id -> orders in it.
func (s *Server) Supplies() map[string][]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]int64{}
	for k, v := range s.supplies {
		out[k] = append([]int64(nil), v...)
	}
	return out
}

// New builds a fake with the given catalog.
func New(token string, cards []wb.Card, warehouses []wb.Warehouse) *Server {
	s := &Server{
		Token:       token,
		Seller:      wb.SellerInfo{Name: "ИП Тестовый продавец", SID: "fake"},
		Warehouses:  warehouses,
		Cards:       cards,
		stocks:      map[int64]map[int64]int{},
		known:       map[int64]bool{},
		multi:       map[int64]bool{},
		rejectNamed: map[int64]string{},
		rejectAnon:  map[int64]bool{},
		silent:      map[int64]bool{},
		supplies:    map[string][]int64{},
		badCodes:    map[string]bool{},
		dropSgtin:   map[int64]bool{},
	}
	for _, w := range warehouses {
		s.stocks[w.ID] = map[int64]int{}
	}
	for _, c := range cards {
		for _, sz := range c.Sizes {
			s.known[sz.ChrtID] = true
			if len(sz.Skus) > 1 {
				s.multi[sz.ChrtID] = true
			}
		}
	}
	return s
}

// SetStock sets an amount directly, as if somebody changed it in the cabinet.
func (s *Server) SetStock(wh, chrt int64, amount int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stocks[wh][chrt] = amount
}

// Stock returns the current amount and whether a record exists.
func (s *Server) Stock(wh, chrt int64) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.stocks[wh][chrt]
	return v, ok
}

// Force429 makes the next n marketplace requests fail with 429.
func (s *Server) Force429(n int) { s.mu.Lock(); s.force429 = n; s.mu.Unlock() }

// RejectNamed: a PUT containing chrt fails with 409 that names the size.
func (s *Server) RejectNamed(chrt int64, reason string) {
	s.mu.Lock()
	s.rejectNamed[chrt] = reason
	s.mu.Unlock()
}

// RejectAnon: a PUT containing chrt fails with 400 that names nothing.
func (s *Server) RejectAnon(chrt int64) { s.mu.Lock(); s.rejectAnon[chrt] = true; s.mu.Unlock() }

// Silent: a PUT answers 204 but does not store chrt.
func (s *Server) Silent(chrt int64) { s.mu.Lock(); s.silent[chrt] = true; s.mu.Unlock() }

// Calls returns a copy of the request log.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// Count counts requests by method and path prefix ("" matches any method).
func (s *Server) Count(method, prefix string) int {
	n := 0
	for _, c := range s.Calls() {
		if (method == "" || c.Method == method) && strings.HasPrefix(c.Path, prefix) {
			n++
		}
	}
	return n
}

// ResetCalls clears the request log.
func (s *Server) ResetCalls() { s.mu.Lock(); s.calls = nil; s.mu.Unlock() }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := &recorder{ResponseWriter: w, status: 200}
	s.serve(rec, r, body)
	s.mu.Lock()
	s.calls = append(s.calls, Call{Method: r.Method, Path: r.URL.Path, Body: string(body), Status: rec.status})
	s.mu.Unlock()
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }

func (s *Server) serve(w http.ResponseWriter, r *http.Request, body []byte) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if auth != s.Token {
		problem(w, http.StatusUnauthorized, "unauthorized", "invalid token")
		return
	}
	path := r.URL.Path
	if (strings.HasPrefix(path, "/api/v3/") || strings.HasPrefix(path, "/api/marketplace/")) && !s.allowMarket(w) {
		return
	}
	switch {
	case path == "/ping":
		writeJSON(w, 200, map[string]string{"TS": time.Now().Format(time.RFC3339), "Status": "OK"})
	case path == "/api/v1/seller-info" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.Seller)
	case path == "/api/v3/warehouses" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.Warehouses)
	case path == "/content/v2/get/cards/list" && r.Method == http.MethodPost:
		s.cardsList(w, body)
	case strings.HasPrefix(path, "/api/v3/stocks/"):
		wh, err := strconv.ParseInt(strings.TrimPrefix(path, "/api/v3/stocks/"), 10, 64)
		s.mu.Lock()
		_, exists := s.stocks[wh]
		s.mu.Unlock()
		if err != nil || !exists {
			problem(w, http.StatusNotFound, "not found", "warehouse not found")
			return
		}
		switch r.Method {
		case http.MethodPost:
			s.readStocks(w, wh, body)
		case http.MethodPut:
			s.updateStocks(w, wh, body)
		default:
			problem(w, http.StatusMethodNotAllowed, "method not allowed", "")
		}
	case path == "/api/v3/orders/new" && r.Method == http.MethodGet:
		s.listOrders(w, true)
	case path == "/api/v3/orders" && r.Method == http.MethodGet:
		s.listOrders(w, false)
	case path == "/api/v3/orders/status" && r.Method == http.MethodPost:
		s.orderStatuses(w, body)
	case path == "/api/marketplace/v3/orders/meta" && r.Method == http.MethodPost:
		s.ordersMeta(w, body)
	case path == "/api/v3/supplies" && r.Method == http.MethodPost:
		s.createSupply(w, body)
	case strings.HasPrefix(path, "/api/marketplace/v3/supplies/") && strings.HasSuffix(path, "/orders") && r.Method == http.MethodPatch:
		s.addToSupply(w, strings.TrimSuffix(strings.TrimPrefix(path, "/api/marketplace/v3/supplies/"), "/orders"), body)
	case strings.HasPrefix(path, "/api/v3/orders/") && strings.HasSuffix(path, "/meta/sgtin") && r.Method == http.MethodPut:
		id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/api/v3/orders/"), "/meta/sgtin"), 10, 64)
		s.setSgtin(w, id, body)
	default:
		problem(w, http.StatusNotFound, "not found", path)
	}
}

func (s *Server) listOrders(w http.ResponseWriter, onlyNew bool) {
	s.mu.Lock()
	out := []wb.Order{}
	for _, o := range s.orders {
		if onlyNew && (o.Supplier != "new" || strings.Contains(o.WbStatus, "cancel")) {
			continue
		}
		x := o.Order
		if !onlyNew {
			x.RequiredMeta = nil // like the sandbox: the list has no requiredMeta
		}
		out = append(out, x)
	}
	s.mu.Unlock()
	if onlyNew {
		writeJSON(w, 200, map[string]any{"orders": out})
		return
	}
	writeJSON(w, 200, map[string]any{"orders": out, "next": 0})
}

func (s *Server) ids(w http.ResponseWriter, body []byte, max int) ([]int64, bool) {
	var req struct {
		Orders []int64 `json:"orders"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Orders) == 0 || len(req.Orders) > max {
		problem(w, http.StatusBadRequest, "bad request", fmt.Sprintf("orders: 1..%d", max))
		return nil, false
	}
	return req.Orders, true
}

func (s *Server) find(id int64) *FakeOrder {
	for _, o := range s.orders {
		if o.ID == id {
			return o
		}
	}
	return nil
}

func (s *Server) orderStatuses(w http.ResponseWriter, body []byte) {
	ids, ok := s.ids(w, body, 1000)
	if !ok {
		return
	}
	s.mu.Lock()
	out := []wb.OrderStatus{}
	for _, id := range ids {
		if o := s.find(id); o != nil {
			out = append(out, wb.OrderStatus{ID: id, SupplierStatus: o.Supplier, WbStatus: o.WbStatus})
		}
	}
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"orders": out})
}

func (s *Server) ordersMeta(w http.ResponseWriter, body []byte) {
	ids, ok := s.ids(w, body, 100)
	if !ok {
		return
	}
	s.mu.Lock()
	out := []wb.OrderMeta{}
	for _, id := range ids {
		o := s.find(id)
		if o == nil {
			continue
		}
		m := wb.OrderMeta{ID: id, MetaDetails: []wb.MetaDetail{}}
		if o.Requires("sgtin") || o.Sgtin != "" {
			d := wb.MetaDetail{Key: "sgtin", Decision: "required"}
			if o.Sgtin != "" {
				v := o.Sgtin
				d.Value, d.Decision = &v, "filled"
				if s.badCodes[v] {
					d.Decision = "invalid"
				}
			}
			m.MetaDetails = append(m.MetaDetails, d)
		}
		out = append(out, m)
	}
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"orders": out})
}

func (s *Server) createSupply(w http.ResponseWriter, body []byte) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Name == "" {
		problem(w, http.StatusBadRequest, "bad request", "name is required")
		return
	}
	s.mu.Lock()
	id := fmt.Sprintf("WB-GI-%d", 1000+len(s.supplies))
	s.supplies[id] = []int64{}
	s.mu.Unlock()
	writeJSON(w, 201, map[string]string{"id": id})
}

func (s *Server) addToSupply(w http.ResponseWriter, supply string, body []byte) {
	ids, ok := s.ids(w, body, 100)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.supplies[supply]; !exists {
		problem(w, http.StatusNotFound, "not found", "supply not found")
		return
	}
	for _, id := range ids {
		if o := s.find(id); o == nil || o.Supplier != "new" {
			problem(w, http.StatusConflict, "conflict", fmt.Sprintf("order %d cannot be added", id))
			return
		}
	}
	for _, id := range ids {
		s.find(id).Supplier = "confirm"
		s.supplies[supply] = append(s.supplies[supply], id)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setSgtin(w http.ResponseWriter, id int64, body []byte) {
	var req struct {
		Sgtins []string `json:"sgtins"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Sgtins) != 1 {
		problem(w, http.StatusBadRequest, "bad request", "sgtins: one code")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.find(id)
	switch {
	case o == nil:
		problem(w, http.StatusNotFound, "not found", "order not found")
	case o.Supplier != "confirm":
		problem(w, http.StatusConflict, "conflict", "order must be in confirm status")
	case o.Sgtin != "":
		problem(w, http.StatusConflict, "conflict", "sgtin is already set")
	default:
		if !s.dropSgtin[id] {
			o.Sgtin = req.Sgtins[0]
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) allowMarket(w http.ResponseWriter) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	limited := s.force429 > 0 || (s.MinInterval > 0 && now.Sub(s.lastMarket) < s.MinInterval)
	if s.force429 > 0 {
		s.force429--
	}
	if limited {
		retry := "0"
		if s.MinInterval > 0 {
			retry = strconv.Itoa(int((s.MinInterval + time.Second - 1) / time.Second))
		}
		w.Header().Set("X-Ratelimit-Limit", "1")
		w.Header().Set("X-Ratelimit-Reset", retry)
		w.Header().Set("X-Ratelimit-Retry", retry)
		problem(w, http.StatusTooManyRequests, "too many requests", "limited by marketplace")
		return false
	}
	s.lastMarket = now
	w.Header().Set("X-Ratelimit-Remaining", "0")
	return true
}

func (s *Server) cardsList(w http.ResponseWriter, body []byte) {
	var req struct {
		Settings struct {
			Cursor struct {
				Limit     int    `json:"limit"`
				UpdatedAt string `json:"updatedAt"`
				NmID      int64  `json:"nmID"`
			} `json:"cursor"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Settings.Cursor.Limit <= 0 || req.Settings.Cursor.Limit > 100 {
		problem(w, http.StatusBadRequest, "bad request", "cursor.limit must be 1..100")
		return
	}
	cards := append([]wb.Card(nil), s.Cards...)
	sort.Slice(cards, func(i, j int) bool {
		if cards[i].UpdatedAt != cards[j].UpdatedAt {
			return cards[i].UpdatedAt > cards[j].UpdatedAt
		}
		return cards[i].NmID > cards[j].NmID
	})
	start := 0
	if cur := req.Settings.Cursor; cur.UpdatedAt != "" {
		for i, c := range cards {
			if c.UpdatedAt == cur.UpdatedAt && c.NmID == cur.NmID {
				start = i + 1
				break
			}
		}
	}
	end := min(start+req.Settings.Cursor.Limit, len(cards))
	page := wb.CardsPage{Cards: cards[start:end]}
	if n := len(page.Cards); n > 0 {
		page.Cursor = wb.Cursor{UpdatedAt: page.Cards[n-1].UpdatedAt, NmID: page.Cards[n-1].NmID, Total: n}
	}
	writeJSON(w, 200, page)
}

func (s *Server) readStocks(w http.ResponseWriter, wh int64, body []byte) {
	var req struct {
		ChrtIDs []int64 `json:"chrtIds"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.ChrtIDs) == 0 || len(req.ChrtIDs) > wb.MaxStocksPerRequest {
		problem(w, http.StatusBadRequest, "bad request", "chrtIds: 1..1000")
		return
	}
	s.mu.Lock()
	out := []wb.Stock{}
	for _, id := range req.ChrtIDs {
		if v, ok := s.stocks[wh][id]; ok {
			out = append(out, wb.Stock{ChrtID: id, Amount: v})
			if s.multi[id] { // the sandbox returns such sizes twice
				out = append(out, wb.Stock{ChrtID: id, Amount: v})
			}
		}
	}
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"stocks": out})
}

func (s *Server) updateStocks(w http.ResponseWriter, wh int64, body []byte) {
	var req struct {
		Stocks []map[string]json.Number `json:"stocks"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Stocks) == 0 || len(req.Stocks) > wb.MaxStocksPerRequest {
		problem(w, http.StatusBadRequest, "bad request", "stocks: 1..1000")
		return
	}
	items := make([]wb.Stock, 0, len(req.Stocks))
	for _, m := range req.Stocks {
		if _, ok := m["sku"]; ok {
			problem(w, http.StatusBadRequest, "bad request", "sku is not supported, use chrtId")
			return
		}
		id, err1 := m["chrtId"].Int64()
		amt, err2 := m["amount"].Int64()
		if err1 != nil || err2 != nil || amt < 0 {
			problem(w, http.StatusBadRequest, "bad request", "chrtId and amount >= 0 are required")
			return
		}
		items = append(items, wb.Stock{ChrtID: id, Amount: int(amt)})
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range items {
		if s.rejectAnon[it.ChrtID] {
			problem(w, http.StatusBadRequest, "bad request", "invalid request body")
			return
		}
	}
	var conflicts []map[string]any
	for _, it := range items {
		reason, named := s.rejectNamed[it.ChrtID]
		if !s.known[it.ChrtID] {
			reason, named = "size not found", true
		}
		if named {
			conflicts = append(conflicts, map[string]any{
				"code": "NotFound", "message": reason,
				"data": []map[string]any{{"chrtId": it.ChrtID, "amount": it.Amount}},
			})
		}
	}
	if len(conflicts) > 0 { // like WB: nothing from this request is applied
		writeJSON(w, http.StatusConflict, conflicts)
		return
	}
	for _, it := range items {
		if !s.silent[it.ChrtID] {
			s.stocks[wh][it.ChrtID] = it.Amount
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func problem(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"title": title, "detail": detail, "code": "", "status": status,
		"statusText": http.StatusText(status), "requestId": fmt.Sprintf("fake-%d", time.Now().UnixNano()),
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
