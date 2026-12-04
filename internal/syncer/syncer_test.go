package syncer

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ariramp/wbserv/internal/status"
	"github.com/ariramp/wbserv/internal/wb"
	"github.com/ariramp/wbserv/internal/wbfake"
)

const (
	ours    = int64(156810)
	foreign = int64(863112)
	token   = "test-token"
)

// Catalog of the tests:
//
//	TS-0001  S 101 [2000000000011]   M 102 [2000000000028]
//	TS-0002  S 201 [2000000000035, 2000000000042]  (two barcodes)   M 202 [2000000000059]
//	TS-0003  S 301 [2000000000066]   (on our warehouse, not in the file)
//	OTHER-1  S 401 [2999999999990]   (another collection, not in the file)
func testCards() []wb.Card {
	return []wb.Card{
		{NmID: 1, VendorCode: "TS-0001", UpdatedAt: "2026-12-02T10:00:00Z", Sizes: []wb.Size{
			{ChrtID: 101, TechSize: "S", Skus: []string{"2000000000011"}},
			{ChrtID: 102, TechSize: "M", Skus: []string{"2000000000028"}}}},
		{NmID: 2, VendorCode: "TS-0002", UpdatedAt: "2026-12-02T09:00:00Z", Sizes: []wb.Size{
			{ChrtID: 201, TechSize: "S", Skus: []string{"2000000000035", "2000000000042"}},
			{ChrtID: 202, TechSize: "M", Skus: []string{"2000000000059"}}}},
		{NmID: 3, VendorCode: "TS-0003", UpdatedAt: "2026-12-02T08:00:00Z", Sizes: []wb.Size{
			{ChrtID: 301, TechSize: "S", Skus: []string{"2000000000066"}}}},
		{NmID: 4, VendorCode: "OTHER-1", UpdatedAt: "2026-12-02T07:00:00Z", Sizes: []wb.Size{
			{ChrtID: 401, TechSize: "S", Skus: []string{"2999999999990"}}}},
	}
}

const baseCSV = "баркод;остаток\r\n" +
	"2000000000011;5\r\n" + // same as on WB: nothing to send
	"2000000000028;-2\r\n" + // negative -> 0
	"2000000000035;3\r\n" + // two barcodes of size 201: 3 + 4 = 7
	"2000000000042;4\r\n" +
	"2000000000059;н/д\r\n" + // not a number: size 202 is not touched
	"2000000000097;12\r\n" // no such barcode on WB

type recNotifier struct {
	mu   sync.Mutex
	msgs []string
}

func (n *recNotifier) Notify(_ context.Context, text string) error {
	n.mu.Lock()
	n.msgs = append(n.msgs, text)
	n.mu.Unlock()
	return nil
}

func (n *recNotifier) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.msgs...)
}

type env struct {
	t     *testing.T
	fake  *wbfake.Server
	s     *Syncer
	note  *recNotifier
	path  string
	store *status.Store
}

func newEnv(t *testing.T, csv string, tweak func(*Options)) *env {
	t.Helper()
	fake := wbfake.New(token, testCards(), []wb.Warehouse{
		{ID: foreign, Name: "Склад Реутов", DeliveryType: 1},
		{ID: ours, Name: "Основной склад", DeliveryType: 1},
	})
	for chrt, amt := range map[int64]int{101: 5, 102: 10, 201: 0, 202: 7, 301: 55, 401: 13} {
		fake.SetStock(ours, chrt, amt)
	}
	fake.SetStock(foreign, 101, 999)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	client, err := wb.New(wb.Options{Token: token, ContentURL: srv.URL, MarketplaceURL: srv.URL, CommonURL: srv.URL,
		MaxRetries: 3, BackoffBase: time.Millisecond, AllowedWarehouse: ours})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "stocks.csv")
	if csv != "" {
		writeFile(t, path, csv)
	}
	opt := Options{
		WarehouseID: ours, StocksFile: path, MultiBarcode: "sum", Verify: true,
		CatalogRefresh: time.Hour, MinRowsShare: 0.5,
		GuardMaxChangeShare: 1, GuardMaxZeroShare: 1, GuardMinItems: 1, PassTimeout: 10 * time.Second,
	}
	if tweak != nil {
		tweak(&opt)
	}
	store := status.NewStore(status.Info{})
	note := &recNotifier{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &env{t: t, fake: fake, s: New(opt, client, store, note, log), note: note, path: path, store: store}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *env) pass() *status.Report { return e.s.RunPass(context.Background()) }

func (e *env) stock(chrt int64) int {
	v, _ := e.fake.Stock(ours, chrt)
	return v
}

func (e *env) want(chrt int64, amount int) {
	e.t.Helper()
	if got := e.stock(chrt); got != amount {
		e.t.Errorf("stock of %d = %d, want %d", chrt, got, amount)
	}
}

func findIssue(r *status.Report, chrt int64, stage, sev string) *status.ItemIssue {
	for i := range r.Issues {
		if r.Issues[i].ChrtID == chrt && r.Issues[i].Stage == stage && r.Issues[i].Severity == sev {
			return &r.Issues[i]
		}
	}
	return nil
}

func TestReconcileThenIncremental(t *testing.T) {
	e := newEnv(t, baseCSV, nil)

	r := e.pass()
	if r.Outcome != status.OutcomeOK || r.Mode != "reconcile" {
		t.Fatalf("outcome=%s mode=%s msg=%s", r.Outcome, r.Mode, r.Message)
	}
	e.want(101, 5)  // unchanged
	e.want(102, 0)  // -2 -> 0
	e.want(201, 7)  // 3 + 4
	e.want(202, 7)  // "н/д": left as is
	e.want(301, 55) // not in the file: left as is
	e.want(401, 13) // another collection: left as is
	if v, _ := e.fake.Stock(foreign, 101); v != 999 {
		t.Errorf("foreign warehouse changed: %d", v)
	}

	c := r.Counts
	if c.Managed != 3 || c.Planned != 2 || c.Updated != 2 || c.Skipped != 1 || c.NotOnWB != 1 || c.NotInFile != 2 || c.Failed != 0 {
		t.Errorf("counts: %+v", c)
	}
	if findIssue(r, 202, "file", status.SevError) == nil {
		t.Error("н/д is not reported for size 202")
	}
	if findIssue(r, 102, "file", status.SevWarning) == nil {
		t.Error("negative value is not reported")
	}
	if findIssue(r, 201, "file", status.SevInfo) == nil {
		t.Error("two-barcode size is not explained")
	}
	// Exactly one PUT with exactly the two changed sizes; nothing went to the foreign warehouse.
	puts := 0
	for _, call := range e.fake.Calls() {
		if strings.HasPrefix(call.Path, "/api/v3/stocks/"+itoa(foreign)) {
			t.Errorf("request to the foreign warehouse: %+v", call)
		}
		if call.Method == "PUT" {
			puts++
			if !strings.Contains(call.Body, `"chrtId":102`) || !strings.Contains(call.Body, `"chrtId":201`) || strings.Contains(call.Body, `"chrtId":101`) {
				t.Errorf("PUT body: %s", call.Body)
			}
		}
	}
	if puts != 1 {
		t.Errorf("PUT requests = %d, want 1", puts)
	}

	// Second pass: nothing changed in the file, nothing is sent.
	e.fake.ResetCalls()
	r = e.pass()
	if r.Mode != "incremental" || r.Counts.Planned != 0 || e.fake.Count("PUT", "") != 0 {
		t.Errorf("idle pass: mode=%s planned=%d puts=%d", r.Mode, r.Counts.Planned, e.fake.Count("PUT", ""))
	}
	if e.fake.Count("", "/api/v3/stocks") != 0 {
		t.Errorf("idle incremental pass read stocks: %d", e.fake.Count("", "/api/v3/stocks"))
	}

	// One value changes: only that size is sent.
	writeFile(t, e.path, strings.Replace(baseCSV, "2000000000011;5", "2000000000011;8", 1))
	e.fake.ResetCalls()
	r = e.pass()
	if r.Counts.Planned != 1 || r.Counts.Updated != 1 {
		t.Errorf("counts after change: %+v", r.Counts)
	}
	e.want(101, 8)
}

func TestMissingOrEmptyFileTouchesNothing(t *testing.T) {
	e := newEnv(t, "", nil) // no file at all

	r := e.pass()
	if r.Outcome != status.OutcomeFile || len(e.fake.Calls()) != 0 {
		t.Fatalf("outcome=%s calls=%d", r.Outcome, len(e.fake.Calls()))
	}
	if n := len(e.note.all()); n != 1 || !strings.Contains(e.note.all()[0], "файла нет") {
		t.Fatalf("notifications: %v", e.note.all())
	}
	e.pass() // still missing: no second message
	if n := len(e.note.all()); n != 1 {
		t.Errorf("repeated notification: %v", e.note.all())
	}

	writeFile(t, e.path, "баркод;остаток\r\n") // header only = empty
	r = e.pass()
	if r.Outcome != status.OutcomeFile || len(e.fake.Calls()) != 0 {
		t.Errorf("empty file: outcome=%s calls=%d", r.Outcome, len(e.fake.Calls()))
	}
	if n := len(e.note.all()); n != 2 {
		t.Errorf("empty file must be reported too: %v", e.note.all())
	}
	if snap := e.store.Snapshot(); len(snap.Alerts) != 1 || snap.Alerts[0].Key != "file" {
		t.Errorf("alerts: %+v", snap.Alerts)
	}

	writeFile(t, e.path, baseCSV)
	r = e.pass()
	if r.Outcome != status.OutcomeOK {
		t.Fatalf("recovered: %s %s", r.Outcome, r.Message)
	}
	if !strings.Contains(strings.Join(e.note.all(), "\n"), "снова в порядке") {
		t.Errorf("no recovery message: %v", e.note.all())
	}
	e.want(102, 0)
}

func TestTruncatedFileIsNotTrusted(t *testing.T) {
	e := newEnv(t, baseCSV, nil)
	e.pass()
	e.fake.ResetCalls()
	writeFile(t, e.path, "баркод;остаток\n2000000000011;0\n") // 1 row instead of 6
	r := e.pass()
	if r.Outcome != status.OutcomeFile || len(e.fake.Calls()) != 0 {
		t.Errorf("outcome=%s calls=%d", r.Outcome, len(e.fake.Calls()))
	}
	e.want(101, 5)
}

func TestGuardHoldsMassChangeUntilConfirmed(t *testing.T) {
	e := newEnv(t, baseCSV, func(o *Options) { o.GuardMaxChangeShare = 0.5 })
	r := e.pass() // 2 of 3 sizes would change
	if r.Outcome != status.OutcomeConfirm || e.fake.Count("PUT", "") != 0 || r.Plan == nil || r.Plan.Changes != 2 {
		t.Fatalf("outcome=%s puts=%d plan=%+v", r.Outcome, e.fake.Count("PUT", ""), r.Plan)
	}
	if r.Plan.Zeroing != 1 {
		t.Errorf("zeroing = %d, want 1 (size 102: 10 -> 0)", r.Plan.Zeroing)
	}
	e.s.Confirm()
	r = e.pass()
	if r.Outcome != status.OutcomeOK || r.Counts.Updated != 2 {
		t.Fatalf("after confirm: %s %+v", r.Outcome, r.Counts)
	}
	e.want(102, 0)
}

func TestFindsTheBadSizeInARejectedBatch(t *testing.T) {
	e := newEnv(t, baseCSV, nil)
	e.fake.SetStock(ours, 101, 1) // now three sizes differ: 101, 102, 201
	e.fake.RejectAnon(102)        // WB rejects the batch without saying why
	r := e.pass()
	if r.Outcome != status.OutcomePartial || r.Counts.Updated != 2 || r.Counts.Failed != 1 {
		t.Fatalf("outcome=%s counts=%+v", r.Outcome, r.Counts)
	}
	e.want(101, 5)
	e.want(201, 7)
	e.want(102, 10)
	if is := findIssue(r, 102, "send", status.SevError); is == nil || is.VendorCode != "TS-0001" || is.Size != "M" {
		t.Errorf("bad size not reported: %+v", r.Issues)
	}
	// The rejected value is not re-sent on every pass.
	e.fake.ResetCalls()
	r = e.pass()
	if e.fake.Count("PUT", "") != 0 || findIssue(r, 102, "send", status.SevError) == nil {
		t.Errorf("puts=%d issues=%+v", e.fake.Count("PUT", ""), r.Issues)
	}
}

func TestNamedConflictResendsTheRest(t *testing.T) {
	e := newEnv(t, baseCSV, nil)
	e.fake.RejectNamed(201, "карточка заблокирована")
	r := e.pass()
	if r.Counts.Updated != 1 || r.Counts.Failed != 1 || e.fake.Count("PUT", "") != 2 {
		t.Fatalf("counts=%+v puts=%d", r.Counts, e.fake.Count("PUT", ""))
	}
	if is := findIssue(r, 201, "send", status.SevError); is == nil || !strings.Contains(is.Reason, "карточка заблокирована") {
		t.Errorf("issue: %+v", is)
	}
	e.want(102, 0)
}

func TestSilentlyIgnoredUpdateIsCaught(t *testing.T) {
	e := newEnv(t, baseCSV, nil)
	e.fake.Silent(201) // 204, but nothing stored
	r := e.pass()
	is := findIssue(r, 201, "verify", status.SevError)
	if is == nil || is.OnWB == nil || *is.OnWB != 0 || *is.Sent != 7 {
		t.Fatalf("silent failure not caught: %+v", r.Issues)
	}
	if r.Outcome != status.OutcomePartial {
		t.Errorf("outcome = %s", r.Outcome)
	}
}

func TestRateLimitedSandbox(t *testing.T) {
	e := newEnv(t, baseCSV, nil)
	e.fake.Force429(3)
	r := e.pass()
	if r.Outcome != status.OutcomeOK {
		t.Fatalf("outcome=%s msg=%s", r.Outcome, r.Message)
	}
	e.want(201, 7)
}

func TestDryRunSendsNothing(t *testing.T) {
	e := newEnv(t, baseCSV, func(o *Options) { o.DryRun = true })
	r := e.pass()
	if r.Outcome != status.OutcomeDryRun || e.fake.Count("PUT", "") != 0 || r.Plan.Changes != 2 {
		t.Errorf("outcome=%s puts=%d plan=%+v", r.Outcome, e.fake.Count("PUT", ""), r.Plan)
	}
}

func TestUnknownWarehouseIsAConfigError(t *testing.T) {
	e := newEnv(t, baseCSV, func(o *Options) { o.WarehouseID = 42 })
	r := e.pass()
	if r.Outcome != status.OutcomeWB || !strings.Contains(r.Message, "156810") || e.fake.Count("PUT", "") != 0 {
		t.Errorf("outcome=%s msg=%s", r.Outcome, r.Message)
	}
	if len(e.note.all()) != 1 {
		t.Errorf("config error must be reported at once: %v", e.note.all())
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// The real export against a sandbox-like catalog: ~600 cards with 5 sizes,
// several pages of cards, a few sizes with two barcodes, some barcodes of the
// file missing on WB. A full pass must take a handful of requests, not
// one per size.
func TestRealExportSandboxLike(t *testing.T) {
	data, err := os.ReadFile("../stockfile/testdata/stocks.csv")
	if err != nil {
		t.Fatal(err)
	}
	var barcodes []string
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")[1:] {
		if bc, _, ok := strings.Cut(line, ";"); ok {
			barcodes = append(barcodes, bc)
		}
	}
	var cards []wb.Card
	chrt := int64(1000)
	for i := 0; i+5 <= len(barcodes)-100; i += 5 { // the last 100 rows have no card on WB
		card := wb.Card{NmID: int64(i + 1), VendorCode: "TS-" + strconv.Itoa(i/5),
			UpdatedAt: time.Date(2026, 12, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339Nano)}
		for j, sz := range []string{"S", "M", "L", "XL", "XXL"} {
			chrt++
			card.Sizes = append(card.Sizes, wb.Size{ChrtID: chrt, TechSize: sz, Skus: []string{barcodes[i+j]}})
		}
		cards = append(cards, card)
	}
	fake := wbfake.New(token, cards, []wb.Warehouse{{ID: ours, Name: "Основной склад", DeliveryType: 1}})
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	client, _ := wb.New(wb.Options{Token: token, ContentURL: srv.URL, MarketplaceURL: srv.URL, CommonURL: srv.URL,
		MaxRetries: 3, BackoffBase: time.Millisecond, AllowedWarehouse: ours})
	s := New(Options{WarehouseID: ours, StocksFile: "../stockfile/testdata/stocks.csv", Verify: true, CatalogRefresh: time.Hour,
		GuardMaxChangeShare: 1, GuardMaxZeroShare: 1, PassTimeout: 30 * time.Second},
		client, status.NewStore(status.Info{}), nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	r := s.RunPass(context.Background())
	if r.Outcome != status.OutcomeOK {
		t.Fatalf("outcome=%s msg=%s", r.Outcome, r.Message)
	}
	c := r.Counts
	t.Logf("counts: %+v", c)
	if c.Updated != c.Planned || c.Planned < 2500 {
		t.Errorf("counts: %+v", c)
	}
	if puts := fake.Count("PUT", ""); puts != 3 {
		t.Errorf("PUT requests = %d, want 3 batches of <=1000", puts)
	}
	if pages := fake.Count("POST", "/content/"); pages < 6 {
		t.Errorf("catalog pages = %d", pages)
	}
	if c.Requests > 20 {
		t.Errorf("a full pass took %d requests", c.Requests)
	}
}
