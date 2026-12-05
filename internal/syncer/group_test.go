package syncer

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ariramp/wbserv/internal/status"
	"github.com/ariramp/wbserv/internal/wb"
	"github.com/ariramp/wbserv/internal/wbfake"
)

func newGroupEnv(t *testing.T, csv string) (*wbfake.Server, *Group, string) {
	t.Helper()
	fake := wbfake.New(token, testCards(), []wb.Warehouse{
		{ID: foreign, Name: "Склад Реутов", DeliveryType: 1},
		{ID: ours, Name: "Основной склад", DeliveryType: 1},
	})
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	client, err := wb.New(wb.Options{Token: token, ContentURL: srv.URL, MarketplaceURL: srv.URL, CommonURL: srv.URL,
		MaxRetries: 3, BackoffBase: time.Millisecond, AllowedWarehouses: []int64{ours, foreign}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "stocks.csv")
	writeFile(t, path, csv)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var list []*Syncer
	for _, w := range []struct {
		name string
		id   int64
	}{{"Основной", ours}, {"Реутов", foreign}} {
		list = append(list, New(Options{WarehouseID: w.id, WarehouseName: w.name, StocksFile: path, MultiBarcode: "sum",
			Verify: true, CatalogRefresh: time.Hour, MinRowsShare: 0.5, GuardMaxChangeShare: 1, GuardMaxZeroShare: 1,
			GuardMinItems: 1, PassTimeout: 10 * time.Second}, client, status.NewStore(status.Info{}), &recNotifier{}, log))
	}
	g := NewGroup(GroupOptions{StocksFile: path, OrdersLookback: 24 * time.Hour}, client, list, nil, log)
	return fake, g, path
}

func TestOrdersAreSubtractedPerWarehouse(t *testing.T) {
	csv := "баркод;склад;остаток\r\n" +
		"2000000000011;Основной;5\r\n" +
		"2000000000028;Основной;10\r\n" +
		"2000000000011;Реутов;8\r\n"
	fake, g, _ := newGroupEnv(t, csv)
	add := func(id, wh, chrt int64, sup, wbs string) {
		fake.AddOrder(wb.Order{ID: id, WarehouseID: wh, ChrtID: chrt}, sup, wbs)
	}
	add(1, ours, 101, "new", "waiting")                   // subtract
	add(2, ours, 101, "confirm", "waiting")               // subtract
	add(3, ours, 101, "complete", "sorted")               // already not in the file
	add(4, ours, 101, "cancel", "canceled")               // back on the shelf
	add(5, ours, 101, "new", "canceled_by_client")        // cancelled by the buyer
	add(6, foreign, 101, "new", "waiting")                // other warehouse
	add(7, foreign, 102, "confirm", "declined_by_client") // cancelled, other warehouse

	reps := g.RunPass(context.Background())
	for _, r := range reps {
		if r.Outcome != status.OutcomeOK {
			t.Fatalf("%s: outcome %s: %s", r.Warehouse, r.Outcome, r.Message)
		}
	}
	check := func(wh, chrt int64, want int) {
		t.Helper()
		if got, _ := fake.Stock(wh, chrt); got != want {
			t.Errorf("stock %d/%d = %d, want %d", wh, chrt, got, want)
		}
	}
	check(ours, 101, 3)    // 5 - 2 active
	check(ours, 102, 10)   // no orders
	check(foreign, 101, 7) // 8 - 1
	if reps[0].Counts.Reserved != 2 || reps[0].Counts.ActiveOrders != 2 || reps[0].Counts.OtherOrders != 3 {
		t.Errorf("counts of Основной: %+v", reps[0].Counts)
	}

	// The file did not change, but an order was cancelled: recalculated anyway.
	fake.SetOrderStatus(2, "cancel", "canceled")
	g.RunPass(context.Background())
	check(ours, 101, 4)
}

func TestWarehouseMissingInFileIsNotTouched(t *testing.T) {
	fake, g, _ := newGroupEnv(t, "баркод;склад;остаток\r\n2000000000011;Основной;5\r\n")
	fake.SetStock(foreign, 101, 999)
	reps := g.RunPass(context.Background())
	if reps[0].Outcome != status.OutcomeOK {
		t.Errorf("Основной: %s %s", reps[0].Outcome, reps[0].Message)
	}
	if reps[1].Outcome != status.OutcomeFile {
		t.Errorf("Реутов: outcome %s, want file problem", reps[1].Outcome)
	}
	if v, _ := fake.Stock(foreign, 101); v != 999 {
		t.Errorf("Реутов was changed: %d", v)
	}
}

func TestOldFormatWithSeveralWarehousesSendsNothing(t *testing.T) {
	fake, g, _ := newGroupEnv(t, "баркод;остаток\r\n2000000000011;5\r\n")
	for _, r := range g.RunPass(context.Background()) {
		if r.Outcome != status.OutcomeFile {
			t.Errorf("%s: outcome %s, want file problem", r.Warehouse, r.Outcome)
		}
	}
	if n := fake.Count("PUT", "/api/v3/stocks/"); n != 0 {
		t.Errorf("%d stock writes", n)
	}
}
