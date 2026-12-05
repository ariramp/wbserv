package wb_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ariramp/wbserv/internal/wb"
	"github.com/ariramp/wbserv/internal/wbfake"
)

const token = "secret-token-123"

func setup(t *testing.T) (*wb.Client, *wbfake.Server, *bytes.Buffer) {
	t.Helper()
	cards := []wb.Card{{NmID: 1, VendorCode: "A", UpdatedAt: "2026-12-01T00:00:00Z",
		Sizes: []wb.Size{{ChrtID: 11, TechSize: "S", Skus: []string{"100"}}, {ChrtID: 12, TechSize: "M", Skus: []string{"101"}}}}}
	fake := wbfake.New(token, cards, []wb.Warehouse{{ID: 1, Name: "Наш", DeliveryType: 1}, {ID: 2, Name: "Чужой", DeliveryType: 1}})
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	var logBuf bytes.Buffer
	c, err := wb.New(wb.Options{
		Token: token, ContentURL: srv.URL, MarketplaceURL: srv.URL, CommonURL: srv.URL,
		MaxRetries: 3, BackoffBase: time.Millisecond, AllowedWarehouse: 1,
		HTTPLog: slog.New(slog.NewJSONHandler(&logBuf, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, fake, &logBuf
}

func TestRetries429ThenSucceeds(t *testing.T) {
	c, fake, _ := setup(t)
	fake.Force429(2)
	if err := c.UpdateStocks(context.Background(), 1, []wb.Stock{{ChrtID: 11, Amount: 5}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := fake.Stock(1, 11); got != 5 {
		t.Errorf("stock = %d", got)
	}
	if n := fake.Count("PUT", "/api/v3/stocks/1"); n != 3 {
		t.Errorf("PUT calls = %d, want 3 (2x429 + success)", n)
	}
}

func TestGivesUpAfterMaxRetries(t *testing.T) {
	c, fake, _ := setup(t)
	fake.Force429(10)
	err := c.UpdateStocks(context.Background(), 1, []wb.Stock{{ChrtID: 11, Amount: 5}})
	var ae *wb.APIError
	if !errors.As(err, &ae) || ae.Status != 429 || !ae.Temporary() {
		t.Fatalf("err = %v", err)
	}
	if n := fake.Count("PUT", ""); n != 4 {
		t.Errorf("calls = %d, want 1 + 3 retries", n)
	}
}

func TestNoRetryOn4xxAndNamedSizes(t *testing.T) {
	c, fake, _ := setup(t)
	fake.RejectNamed(12, "товар заблокирован")
	err := c.UpdateStocks(context.Background(), 1, []wb.Stock{{ChrtID: 11, Amount: 1}, {ChrtID: 12, Amount: 2}})
	var ae *wb.APIError
	if !errors.As(err, &ae) || ae.Status != 409 {
		t.Fatalf("err = %v", err)
	}
	if len(ae.ChrtIDs) != 1 || ae.ChrtIDs[0] != 12 || !strings.Contains(ae.Reason(), "товар заблокирован") {
		t.Errorf("parsed error: %+v", ae)
	}
	if n := fake.Count("PUT", ""); n != 1 {
		t.Errorf("4xx must not be retried, calls = %d", n)
	}
}

func TestForeignWarehouseIsNeverCalled(t *testing.T) {
	c, fake, _ := setup(t)
	err := c.UpdateStocks(context.Background(), 2, []wb.Stock{{ChrtID: 11, Amount: 1}})
	if !errors.Is(err, wb.ErrForeignWarehouse) {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.GetStocks(context.Background(), 2, []int64{11}); !errors.Is(err, wb.ErrForeignWarehouse) {
		t.Fatalf("read err = %v", err)
	}
	if n := len(fake.Calls()); n != 0 {
		t.Errorf("requests sent: %d", n)
	}
}

func TestTokenNeverLogged(t *testing.T) {
	c, _, logBuf := setup(t)
	if _, err := c.Warehouses(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logBuf.String(), token) {
		t.Fatal("token leaked into the HTTP log")
	}
	if !strings.Contains(logBuf.String(), `"response_body"`) || !strings.Contains(logBuf.String(), "Наш") {
		t.Errorf("response body not logged: %s", logBuf.String())
	}
}

func TestValidatesOptions(t *testing.T) {
	if _, err := wb.New(wb.Options{Token: "x", ContentURL: "not a url", MarketplaceURL: "", CommonURL: "ftp://x"}); err == nil {
		t.Error("bad URLs accepted")
	}
	if _, err := wb.New(wb.Options{ContentURL: "https://a.ru", MarketplaceURL: "https://b.ru", CommonURL: "https://c.ru"}); err == nil {
		t.Error("empty token accepted")
	}
}

func TestOrderWritesOnlyForAllowedWarehouses(t *testing.T) {
	c, err := wb.New(wb.Options{Token: "x", ContentURL: "http://127.0.0.1:1", MarketplaceURL: "http://127.0.0.1:1",
		CommonURL: "http://127.0.0.1:1", AllowedWarehouses: []int64{156810, 863112}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, err := range map[string]error{
		"CreateSupply":      func() error { _, err := c.CreateSupply(ctx, 777, "x"); return err }(),
		"AddOrdersToSupply": c.AddOrdersToSupply(ctx, 777, "WB-GI-1", []int64{1}),
		"SetSGTIN":          c.SetSGTIN(ctx, 777, 1, "code"),
		"UpdateStocks":      c.UpdateStocks(ctx, 777, []wb.Stock{{ChrtID: 1, Amount: 1}}),
	} {
		if !errors.Is(err, wb.ErrForeignWarehouse) {
			t.Errorf("%s on a foreign warehouse: %v", name, err)
		}
	}
	if c.Requests() != 0 {
		t.Errorf("%d requests sent", c.Requests())
	}
}
