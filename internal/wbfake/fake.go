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
	if strings.HasPrefix(path, "/api/v3/") && !s.allowMarket(w) {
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
	default:
		problem(w, http.StatusNotFound, "not found", path)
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
