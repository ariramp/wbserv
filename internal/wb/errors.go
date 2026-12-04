package wb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// ErrForeignWarehouse: the client refuses to read or write stocks of any
// warehouse except the configured one.
var ErrForeignWarehouse = errors.New("запрещено работать с остатками этого склада")

// APIError is a non-2xx answer of WB.
type APIError struct {
	Method    string
	Path      string
	Status    int
	Code      string
	Message   string
	RequestID string
	ChrtIDs   []int64 // sizes WB named in the error body, if any
	Body      string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("WB %s %s: HTTP %d", e.Method, e.Path, e.Status)
	if r := e.Reason(); r != "" {
		s += ": " + r
	}
	return s
}

// Reason is a short human-readable explanation.
func (e *APIError) Reason() string {
	switch {
	case e.Code != "" && e.Message != "":
		return e.Code + ": " + e.Message
	case e.Message != "":
		return e.Message
	case e.Code != "":
		return e.Code
	}
	return http.StatusText(e.Status)
}

// Temporary errors are worth retrying later.
func (e *APIError) Temporary() bool { return e.Status == http.StatusTooManyRequests || e.Status >= 500 }

// Auth errors mean the token is wrong or lacks access: retrying is useless.
func (e *APIError) Auth() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
}

// NetError is a transport failure after all retries.
type NetError struct {
	Op  string
	Err error
}

func (e *NetError) Error() string { return "WB " + e.Op + ": " + e.Err.Error() }
func (e *NetError) Unwrap() error { return e.Err }

// parseAPIError understands both WB error shapes: an object
// {"code","message","title","detail","requestId","data"} and an array of
// {"code","message","data":[{"chrtId":..}]}. Sizes are collected from any
// "chrtId"/"chrtID" key anywhere in the body, so an unknown shape still
// tells us which items were rejected when WB names them.
func parseAPIError(method, path string, status int, h http.Header, body []byte) *APIError {
	e := &APIError{Method: method, Path: path, Status: status, Body: string(body),
		RequestID: h.Get("X-Request-Id")}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		e.Message = strings.TrimSpace(truncate(string(body), 300))
		return e
	}
	var codes, msgs []string
	ids := map[int64]bool{}
	walk(v, func(k string, val any) {
		switch strings.ToLower(k) {
		case "code", "errorcode":
			if s, ok := val.(string); ok && s != "" {
				codes = append(codes, s)
			}
		case "message", "detail", "errortext":
			if s, ok := val.(string); ok && s != "" {
				msgs = append(msgs, s)
			}
		case "title":
			if s, ok := val.(string); ok && s != "" && len(msgs) == 0 {
				msgs = append(msgs, s)
			}
		case "requestid":
			if s, ok := val.(string); ok && e.RequestID == "" {
				e.RequestID = s
			}
		case "chrtid":
			if n, ok := val.(json.Number); ok {
				if id, err := n.Int64(); err == nil {
					ids[id] = true
				}
			}
		}
	})
	e.Code = strings.Join(uniq(codes), ", ")
	e.Message = strings.Join(uniq(msgs), "; ")
	for id := range ids {
		e.ChrtIDs = append(e.ChrtIDs, id)
	}
	sort.Slice(e.ChrtIDs, func(i, j int) bool { return e.ChrtIDs[i] < e.ChrtIDs[j] })
	return e
}

func walk(v any, f func(key string, val any)) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			f(k, t[k])
			walk(t[k], f)
		}
	case []any:
		for _, x := range t {
			walk(x, f)
		}
	}
}

func uniq(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
