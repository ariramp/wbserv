package wb

import (
	"net/http"
	"testing"
	"time"
)

func TestParseSandbox429(t *testing.T) {
	// Real answer of the training sandbox.
	body := `{"title":"too many requests","detail":"limited by marketplace","code":"","requestId":"26bcf657d9404739aea41874f708ea40","origin":"ag-marketplace","status":429,"statusText":"Too Many Requests","timestamp":"2026-12-03T12:13:36Z"}`
	h := http.Header{}
	h.Set("X-Ratelimit-Retry", "1")
	e := parseAPIError("POST", "/api/v3/stocks/1", 429, h, []byte(body))
	if e.Message != "limited by marketplace" || e.RequestID != "26bcf657d9404739aea41874f708ea40" || !e.Temporary() {
		t.Errorf("%+v", e)
	}
	if d := retryAfter(h); d < time.Second || d > 2*time.Second {
		t.Errorf("retryAfter = %v", d)
	}
	if d := retryAfter(http.Header{}); d != time.Second {
		t.Errorf("default retryAfter = %v", d)
	}
}

func TestParseConflictArray(t *testing.T) {
	body := `[{"code":"NotFound","message":"Размер не найден","data":[{"chrtId":101,"amount":5},{"chrtId":102,"amount":0}]},
	          {"code":"UploadDataLimit","message":"Слишком много","data":{"chrtID":7}}]`
	e := parseAPIError("PUT", "/x", 409, http.Header{}, []byte(body))
	if len(e.ChrtIDs) != 3 || e.ChrtIDs[0] != 7 || e.ChrtIDs[1] != 101 || e.ChrtIDs[2] != 102 {
		t.Errorf("ChrtIDs = %v", e.ChrtIDs)
	}
	if e.Code != "NotFound, UploadDataLimit" || e.Message != "Размер не найден; Слишком много" {
		t.Errorf("code=%q message=%q", e.Code, e.Message)
	}
}

func TestParseNonJSON(t *testing.T) {
	e := parseAPIError("GET", "/x", 502, http.Header{}, []byte("<html>Bad Gateway</html>"))
	if e.Message == "" || !e.Temporary() {
		t.Errorf("%+v", e)
	}
}
