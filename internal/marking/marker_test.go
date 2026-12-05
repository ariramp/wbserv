package marking

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ariramp/wbserv/internal/catalog"
	"github.com/ariramp/wbserv/internal/orders"
	"github.com/ariramp/wbserv/internal/status"
	"github.com/ariramp/wbserv/internal/wb"
	"github.com/ariramp/wbserv/internal/wbfake"
)

const (
	token = "t"
	main  = int64(156810)
	reu   = int64(863112)
	other = int64(999)
)

// Codes like the customer's file: TS-0253 M, TS-0225 XL (not marked), TS-0138 M; CRLF.
const codesFile = "0102083522381985" + "21qHt55abZb1FjX" + GS + "93Uwfg\r\n" +
	"0102075775955327" + "21SMDAp9JK0J9ps" + GS + "93gl24\r\n" +
	"0102087170043806" + "21GNtkEQkg4na3M" + GS + "93H83u\r\n"

type rec struct {
	mu   sync.Mutex
	msgs []string
}

func (r *rec) Notify(_ context.Context, s string) error {
	r.mu.Lock()
	r.msgs = append(r.msgs, s)
	r.mu.Unlock()
	return nil
}

type env struct {
	t     *testing.T
	fake  *wbfake.Server
	m     *Marker
	c     *wb.Client
	board *status.Board
	note  *rec
}

func newEnv(t *testing.T, dry bool) *env {
	t.Helper()
	cards := []wb.Card{
		{NmID: 1, VendorCode: "TS-0138", UpdatedAt: "2026-12-01T00:00:03Z", Sizes: []wb.Size{
			{ChrtID: 11, TechSize: "M", Skus: []string{"2087170043806"}},
			{ChrtID: 12, TechSize: "L", Skus: []string{"2048647753857"}}}},
		{NmID: 2, VendorCode: "TS-0253", UpdatedAt: "2026-12-01T00:00:02Z", Sizes: []wb.Size{
			{ChrtID: 21, TechSize: "M", Skus: []string{"2083522381985"}}}},
		{NmID: 3, VendorCode: "TS-0225", UpdatedAt: "2026-12-01T00:00:01Z", Sizes: []wb.Size{
			{ChrtID: 31, TechSize: "XL", Skus: []string{"2075775955327"}}}},
	}
	fake := wbfake.New(token, cards, []wb.Warehouse{{ID: main}, {ID: reu}, {ID: other}})
	sg := []string{"sgtin"}
	fake.AddOrder(wb.Order{ID: 1, WarehouseID: main, ChrtID: 11, Article: "TS-0138", Skus: []string{"2087170043806"}, RequiredMeta: sg}, "new", "waiting")
	fake.AddOrder(wb.Order{ID: 2, WarehouseID: main, ChrtID: 12, Article: "TS-0138", Skus: []string{"2048647753857"}, RequiredMeta: sg}, "new", "waiting")
	fake.AddOrder(wb.Order{ID: 3, WarehouseID: main, ChrtID: 21, Article: "TS-0253", Skus: []string{"2083522381985"}}, "new", "waiting") // marked by setting only
	fake.AddOrder(wb.Order{ID: 4, WarehouseID: main, ChrtID: 31, Article: "TS-0225", Skus: []string{"2075775955327"}}, "new", "waiting") // not marked
	fake.AddOrder(wb.Order{ID: 5, WarehouseID: other, ChrtID: 21, Article: "TS-0253", Skus: []string{"2083522381985"}, RequiredMeta: sg}, "new", "waiting")
	fake.AddOrder(wb.Order{ID: 6, WarehouseID: main, ChrtID: 21, Article: "TS-0253", Skus: []string{"2083522381985"}, RequiredMeta: sg}, "cancel", "canceled")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	c, err := wb.New(wb.Options{Token: token, ContentURL: srv.URL, MarketplaceURL: srv.URL, CommonURL: srv.URL,
		MaxRetries: 2, BackoffBase: time.Millisecond, AllowedWarehouses: []int64{main, reu}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codes.txt"), []byte(codesFile), 0o644); err != nil {
		t.Fatal(err)
	}
	board := &status.Board{}
	note := &rec{}
	m := New(Options{CodesFile: filepath.Join(dir, "codes.txt"), MarkedVendorCodes: []string{"TS-0138", "TS-0253"},
		StateFile: filepath.Join(dir, "state.json"), Warehouses: []int64{main, reu}, DryRun: dry},
		c, board, note, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return &env{t: t, fake: fake, m: m, c: c, board: board, note: note}
}

func (e *env) pass() *status.MarkingReport {
	e.t.Helper()
	ctx := context.Background()
	snap, err := orders.Load(ctx, e.c, time.Hour)
	if err != nil {
		e.t.Fatal(err)
	}
	cat, err := catalog.Load(ctx, e.c)
	if err != nil {
		e.t.Fatal(err)
	}
	e.m.Pass(ctx, snap, nil, cat)
	return e.board.Marking()
}

func TestMarkingSupplyAndCodes(t *testing.T) {
	e := newEnv(t, false)
	r := e.pass()

	sup := e.fake.Supplies()
	if len(sup) != 1 {
		t.Fatalf("supplies = %v, want one", sup)
	}
	for id, list := range sup {
		if len(list) != 3 {
			t.Errorf("supply %s has orders %v, want 1, 2, 3", id, list)
		}
	}
	if o := e.fake.Order(1); o.Supplier != "confirm" || o.Sgtin != "0102087170043806"+"21GNtkEQkg4na3M"+GS+"93H83u" {
		t.Errorf("order 1: %+v (code must keep GS)", o)
	}
	if o := e.fake.Order(3); !strings.HasPrefix(o.Sgtin, "0102083522381985") {
		t.Errorf("order 3 code = %q", o.Sgtin)
	}
	if o := e.fake.Order(2); o.Supplier != "confirm" || o.Sgtin != "" {
		t.Errorf("order 2 must be in the supply without a code: %+v", o)
	}
	for _, id := range []int64{4, 5, 6} {
		if o := e.fake.Order(id); o.Supplier == "confirm" || o.Sgtin != "" {
			t.Errorf("order %d must not be touched: %+v", id, o)
		}
	}
	errs := strings.Join(r.Errors, "\n")
	if !strings.Contains(errs, "Задание 2") || !strings.Contains(errs, "TS-0225") {
		t.Errorf("errors must name order 2 and the TS-0225 code:\n%s", errs)
	}
	if len(e.note.msgs) != 2 {
		t.Errorf("notifications = %v", e.note.msgs)
	}

	// Second pass: no new supply, no code attached twice, no repeated notifications.
	e.fake.ResetCalls()
	e.pass()
	if n := e.fake.Count("POST", "/api/v3/supplies") + e.fake.Count("PATCH", "/api/marketplace/v3/supplies/") +
		e.fake.Count("PUT", "/api/v3/orders/"); n != 0 {
		t.Errorf("second pass changed WB %d times: %+v", n, e.fake.Calls())
	}
	if len(e.note.msgs) != 2 {
		t.Errorf("notifications repeated: %v", e.note.msgs)
	}

	// A new marked order later goes into the same supply.
	e.fake.AddOrder(wb.Order{ID: 7, WarehouseID: main, ChrtID: 12, Article: "TS-0138", Skus: []string{"2048647753857"},
		RequiredMeta: []string{"sgtin"}}, "new", "waiting")
	e.pass()
	if sup := e.fake.Supplies(); len(sup) != 1 {
		t.Errorf("second supply created: %v", sup)
	}
}

func TestMarkingDryRunChangesNothing(t *testing.T) {
	e := newEnv(t, true)
	r := e.pass()
	if n := e.fake.Count("POST", "/api/v3/supplies") + e.fake.Count("PATCH", "") + e.fake.Count("PUT", ""); n != 0 {
		t.Errorf("dry run changed WB %d times", n)
	}
	planned := 0
	for _, o := range r.Orders {
		if strings.Contains(o.Action, "будет закреплён код") {
			planned++
		}
	}
	if planned != 2 || len(r.Supplies) != 1 {
		t.Errorf("plan: %d codes, supplies %+v", planned, r.Supplies)
	}
}

func TestLoadCodesKeepsGS(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.txt")
	if err := os.WriteFile(p, []byte(codesFile+"010208717004380621GNtkEQkg4na3M\r\n\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cs, err := LoadCodes(p)
	if err != nil || len(cs) != 4 {
		t.Fatalf("%d codes, %v", len(cs), err)
	}
	if cs[0].Barcode != "2083522381985" || !strings.Contains(cs[0].Value, GS) || strings.HasSuffix(cs[0].Value, "\r") {
		t.Errorf("code 1: %+v", cs[0])
	}
	if cs[3].Err == "" {
		t.Errorf("a code without GS must be an error")
	}
}

func TestRejectedOrLostCodeIsAnError(t *testing.T) {
	e := newEnv(t, false)
	e.fake.RejectCode("0102087170043806" + "21GNtkEQkg4na3M" + GS + "93H83u") // order 1
	e.fake.DropSgtin(3)                                                       // order 3: 204, nothing stored
	r := e.pass()
	byID := map[int64]status.MarkedOrder{}
	for _, o := range r.Orders {
		byID[o.OrderID] = o
	}
	if o := byID[1]; !strings.Contains(o.Error, "decision=invalid") {
		t.Errorf("order 1: %+v", o)
	}
	if o := byID[3]; !strings.Contains(o.Error, "не сохранил") {
		t.Errorf("order 3: %+v", o)
	}
	msgs := strings.Join(e.note.msgs, "\n")
	if !strings.Contains(msgs, "Задание 1 ") || !strings.Contains(msgs, "Задание 3 ") {
		t.Errorf("notifications:\n%s", msgs)
	}

	// Next pass: the rejected code stays an error (read from WB), notified once;
	// the lost one is attached again.
	before := len(e.note.msgs)
	r = e.pass()
	for _, o := range r.Orders {
		if o.OrderID == 1 && !strings.Contains(o.Error, "decision=invalid") {
			t.Errorf("order 1 on the next pass: %+v", o)
		}
	}
	if e.fake.Count("PUT", "/api/v3/orders/3/meta/sgtin") != 2 {
		t.Errorf("lost code of order 3 must be sent again")
	}
	if len(e.note.msgs) != before {
		t.Errorf("repeated notifications: %v", e.note.msgs[before:])
	}
}

// The code goes to WB exactly as the line of the customer's file: 38 bytes,
// GS (0x1D) inside, no spaces, no CR.
func TestSGTINBodyIsExactFileLine(t *testing.T) {
	raw, err := os.ReadFile("../../exchange/marking_codes.txt")
	if err != nil {
		t.Skip("no codes file:", err)
	}
	var line string
	for _, l := range strings.Split(string(raw), "\r\n") {
		if strings.HasPrefix(l, "0102087170043806") {
			line = l
		}
	}
	if line == "" {
		t.Skip("no TS-0138 M code in the file")
	}
	e := newEnv(t, false)
	e.m.opt.CodesFile = "../../exchange/marking_codes.txt"
	e.pass()
	var body string
	for _, c := range e.fake.Calls() {
		if c.Method == "PUT" && c.Path == "/api/v3/orders/1/meta/sgtin" {
			body = c.Body
		}
	}
	var req struct {
		Sgtins []string `json:"sgtins"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil || len(req.Sgtins) != 1 {
		t.Fatalf("body %q: %v", body, err)
	}
	got := req.Sgtins[0]
	t.Logf("строка файла: len=%d %q", len(line), line)
	t.Logf("тело запроса: %s", body)
	t.Logf("код в запросе: len=%d %q", len(got), got)
	if got != line || len(got) != 38 || strings.Count(got, GS) != 1 || strings.ContainsAny(got, " \r\n\t") {
		t.Errorf("code changed on the way: %q, want %q", got, line)
	}
	if o := e.fake.Order(1); o.Sgtin != line {
		t.Errorf("stored %q", o.Sgtin)
	}
}
