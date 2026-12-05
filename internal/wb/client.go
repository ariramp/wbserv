// Package wb is a small client for the parts of the Wildberries seller API
// this service needs. Write access is limited to stocks of one warehouse.
//
// Every request goes through a per-host limiter. 429 and 5xx are retried a
// bounded number of times (429 waits as long as WB says in the
// X-Ratelimit-Retry / Retry-After headers); other 4xx are returned at once,
// because repeating them can never succeed.
package wb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Options configures the client.
type Options struct {
	Token          string
	ContentURL     string
	MarketplaceURL string
	CommonURL      string

	// MinInterval between requests to one API host.
	MinInterval time.Duration
	// MaxRetries for 429, 5xx and network errors.
	MaxRetries int
	// BackoffBase for 5xx and network errors: base, 2*base, 4*base... (max 30s).
	BackoffBase time.Duration
	// AllowedWarehouse and AllowedWarehouses: the only warehouses whose stocks
	// may be read or written and whose orders may be changed.
	AllowedWarehouse  int64
	AllowedWarehouses []int64
	// HTTPLog receives every request and response in full (token masked). May be nil.
	HTTPLog    *slog.Logger
	HTTPClient *http.Client
}

// Client talks to WB.
type Client struct {
	token      string
	hc         *http.Client
	content    *endpoint
	market     *endpoint
	common     *endpoint
	httpLog    *slog.Logger
	maxRetries int
	backoff    time.Duration
	allowedWH  map[int64]bool
	requests   atomic.Int64
}

type endpoint struct {
	name string
	base string
	lim  *limiter
}

// New validates options and builds a client.
func New(opt Options) (*Client, error) {
	if strings.TrimSpace(opt.Token) == "" {
		return nil, errors.New("не задан токен WB")
	}
	c := &Client{
		token:      strings.TrimSpace(opt.Token),
		hc:         opt.HTTPClient,
		httpLog:    opt.HTTPLog,
		maxRetries: opt.MaxRetries,
		backoff:    opt.BackoffBase,
		allowedWH:  map[int64]bool{},
	}
	for _, id := range append([]int64{opt.AllowedWarehouse}, opt.AllowedWarehouses...) {
		if id > 0 {
			c.allowedWH[id] = true
		}
	}
	if c.hc == nil {
		c.hc = &http.Client{Timeout: 60 * time.Second}
	}
	if c.backoff <= 0 {
		c.backoff = time.Second
	}
	var errs []error
	mk := func(name, raw string) *endpoint {
		u, err := url.Parse(strings.TrimSpace(raw))
		if raw == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("адрес %s API задан неверно: %q", name, raw))
			return nil
		}
		return &endpoint{name: name, base: strings.TrimRight(u.String(), "/"), lim: &limiter{interval: opt.MinInterval}}
	}
	c.content = mk("content", opt.ContentURL)
	c.market = mk("marketplace", opt.MarketplaceURL)
	c.common = mk("common", opt.CommonURL)
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// Requests is the number of HTTP requests sent so far (including retries).
func (c *Client) Requests() int64 { return c.requests.Load() }

// Ping checks that an API host answers and accepts the token.
// api is "content", "marketplace" or "common".
func (c *Client) Ping(ctx context.Context, api string) error {
	ep := map[string]*endpoint{"content": c.content, "marketplace": c.market, "common": c.common}[api]
	if ep == nil {
		return fmt.Errorf("неизвестное API %q", api)
	}
	return c.do(ctx, ep, http.MethodGet, "/ping", nil, nil)
}

// SellerInfo returns the seller name (common API).
func (c *Client) SellerInfo(ctx context.Context) (SellerInfo, error) {
	var si SellerInfo
	err := c.do(ctx, c.common, http.MethodGet, "/api/v1/seller-info", nil, &si)
	return si, err
}

// Warehouses lists seller warehouses.
func (c *Client) Warehouses(ctx context.Context) ([]Warehouse, error) {
	var ws []Warehouse
	err := c.do(ctx, c.market, http.MethodGet, "/api/v3/warehouses", nil, &ws)
	return ws, err
}

// CardsPage returns one page of product cards (read only).
func (c *Client) CardsPage(ctx context.Context, cur Cursor, limit int) (*CardsPage, error) {
	cursor := map[string]any{"limit": limit}
	if cur.UpdatedAt != "" {
		cursor["updatedAt"] = cur.UpdatedAt
		cursor["nmID"] = cur.NmID
	}
	body := map[string]any{"settings": map[string]any{
		"cursor": cursor,
		"filter": map[string]any{"withPhoto": -1},
	}}
	var page CardsPage
	err := c.do(ctx, c.content, http.MethodPost, "/content/v2/get/cards/list", body, &page)
	return &page, err
}

// GetStocks reads current stocks of up to 1000 sizes. Sizes without a stock
// record are absent from the answer; a size may also come back twice.
func (c *Client) GetStocks(ctx context.Context, warehouseID int64, chrtIDs []int64) ([]Stock, error) {
	if err := c.checkWarehouse(warehouseID); err != nil {
		return nil, err
	}
	if len(chrtIDs) == 0 || len(chrtIDs) > MaxStocksPerRequest {
		return nil, fmt.Errorf("GetStocks: %d размеров, допустимо 1..%d", len(chrtIDs), MaxStocksPerRequest)
	}
	var res struct {
		Stocks []Stock `json:"stocks"`
	}
	path := "/api/v3/stocks/" + strconv.FormatInt(warehouseID, 10)
	err := c.do(ctx, c.market, http.MethodPost, path, map[string]any{"chrtIds": chrtIDs}, &res)
	return res.Stocks, err
}

// UpdateStocks sets absolute amounts for up to 1000 sizes. It is the only
// method of this client that changes anything on WB.
func (c *Client) UpdateStocks(ctx context.Context, warehouseID int64, items []Stock) error {
	if err := c.checkWarehouse(warehouseID); err != nil {
		return err
	}
	if len(items) == 0 || len(items) > MaxStocksPerRequest {
		return fmt.Errorf("UpdateStocks: %d размеров, допустимо 1..%d", len(items), MaxStocksPerRequest)
	}
	for _, it := range items {
		if it.ChrtID <= 0 || it.Amount < 0 {
			return fmt.Errorf("UpdateStocks: недопустимая позиция %+v", it)
		}
	}
	path := "/api/v3/stocks/" + strconv.FormatInt(warehouseID, 10)
	return c.do(ctx, c.market, http.MethodPut, path, map[string]any{"stocks": items}, nil)
}

func (c *Client) checkWarehouse(id int64) error {
	if len(c.allowedWH) == 0 {
		return fmt.Errorf("%w %d: склад для работы не задан", ErrForeignWarehouse, id)
	}
	if !c.allowedWH[id] {
		allowed := make([]string, 0, len(c.allowedWH))
		for a := range c.allowedWH {
			allowed = append(allowed, strconv.FormatInt(a, 10))
		}
		sort.Strings(allowed)
		return fmt.Errorf("%w %d (разрешены только %s)", ErrForeignWarehouse, id, strings.Join(allowed, ", "))
	}
	return nil
}

func (c *Client) do(ctx context.Context, ep *endpoint, method, path string, in, out any) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	u := ep.base + path
	for attempt := 1; ; attempt++ {
		if err := ep.lim.wait(ctx); err != nil {
			return err
		}
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, body)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", c.token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "wbserv/1.0")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		c.requests.Add(1)
		start := time.Now()
		resp, err := c.hc.Do(req)
		var respBody []byte
		if err == nil {
			respBody, err = io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			resp.Body.Close()
		}
		c.logExchange(req, payload, resp, respBody, attempt, time.Since(start), err)

		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt <= c.maxRetries {
				if err := sleep(ctx, c.backoffFor(attempt)); err != nil {
					return err
				}
				continue
			}
			return &NetError{Op: method + " " + path, Err: errors.New(c.mask(err.Error()))}
		}

		switch st := resp.StatusCode; {
		case st >= 200 && st < 300:
			if out != nil && len(bytes.TrimSpace(respBody)) > 0 {
				if err := json.Unmarshal(respBody, out); err != nil {
					return fmt.Errorf("WB %s %s: не удалось разобрать ответ: %w", method, path, err)
				}
			}
			return nil
		case st == http.StatusTooManyRequests:
			// Wait exactly as long as WB asks; the limiter makes every
			// request to this host wait too, not only this one.
			ep.lim.hold(retryAfter(resp.Header))
			if attempt <= c.maxRetries {
				continue
			}
		case st >= 500:
			if attempt <= c.maxRetries {
				if err := sleep(ctx, c.backoffFor(attempt)); err != nil {
					return err
				}
				continue
			}
		}
		return parseAPIError(method, path, resp.StatusCode, resp.Header, respBody)
	}
}

// retryAfter reads how long WB wants us to wait.
func retryAfter(h http.Header) time.Duration {
	for _, k := range []string{"X-Ratelimit-Retry", "Retry-After"} {
		if v := strings.TrimSpace(h.Get(k)); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
				d := time.Duration(f*float64(time.Second)) + 100*time.Millisecond
				return min(d, time.Minute)
			}
		}
	}
	return time.Second
}

func (c *Client) backoffFor(attempt int) time.Duration {
	d := c.backoff << (attempt - 1)
	if d > 30*time.Second || d <= 0 {
		d = 30 * time.Second
	}
	return d + time.Duration(rand.Int64N(int64(d)/5+1))
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) mask(s string) string {
	if c.token == "" {
		return s
	}
	return strings.ReplaceAll(s, c.token, "***")
}

// logExchange writes the whole request and response. The token never gets
// into the log: the Authorization header is replaced and the token string is
// masked anywhere it could appear.
func (c *Client) logExchange(req *http.Request, payload []byte, resp *http.Response, respBody []byte, attempt int, dur time.Duration, err error) {
	if c.httpLog == nil {
		return
	}
	attrs := []any{
		"method", req.Method,
		"url", c.mask(req.URL.String()),
		"attempt", attempt,
		"duration_ms", dur.Milliseconds(),
		"request_headers", c.headers(req.Header),
		"request_body", c.mask(string(payload)),
	}
	if resp != nil {
		attrs = append(attrs,
			"status", resp.StatusCode,
			"response_headers", c.headers(resp.Header),
			"response_body", c.mask(string(respBody)))
	}
	if err != nil {
		attrs = append(attrs, "error", c.mask(err.Error()))
		c.httpLog.Error("wb_http", attrs...)
		return
	}
	c.httpLog.Info("wb_http", attrs...)
}

func (c *Client) headers(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		if strings.EqualFold(k, "Authorization") {
			out[k] = "***"
			continue
		}
		out[k] = c.mask(strings.Join(v, ", "))
	}
	return out
}
