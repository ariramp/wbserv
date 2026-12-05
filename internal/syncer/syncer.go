// Package syncer runs passes: read the stocks file, map barcodes to WB
// sizes, decide what to change, send it in batches and verify the result.
//
// Safety rules, in the order they are applied:
//   - if the file is missing, empty, still being written or looks truncated,
//     nothing is sent to WB and a person is notified;
//   - only sizes that are in the file are ever changed; sizes on WB that the
//     file does not mention are left alone and listed on the status page;
//   - a pass that would change or zero too large a share of sizes is held
//     back until a person confirms it;
//   - after sending, stocks are read back: WB may answer 204 and still not
//     apply a value.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ariramp/wbserv/internal/catalog"
	"github.com/ariramp/wbserv/internal/notify"
	"github.com/ariramp/wbserv/internal/orders"
	"github.com/ariramp/wbserv/internal/status"
	"github.com/ariramp/wbserv/internal/stockfile"
	"github.com/ariramp/wbserv/internal/wb"
)

// Options of the sync.
type Options struct {
	WarehouseID int64
	// WarehouseName is the warehouse as written in the stocks file ("" for
	// the old two-column file).
	WarehouseName string
	StocksFile    string
	FilePolicy    stockfile.Policy
	MultiBarcode  string // several barcodes of one size: sum | min | max | skip
	Settle        time.Duration
	BatchSize     int
	Verify        bool
	DryRun        bool

	CatalogRefresh    time.Duration
	ReconcileInterval time.Duration // 0: compare with WB only at start
	StaleAfter        time.Duration
	MinRowsShare      float64 // file shorter than this share of the last good one = broken

	GuardMaxChangeShare float64
	GuardMaxZeroShare   float64
	GuardMinItems       int
	BisectBudget        int
	PassTimeout         time.Duration
}

// ConfigError is a problem only a person can fix (e.g. wrong warehouse id).
type ConfigError struct{ Msg string }

func (e *ConfigError) Error() string { return e.Msg }

type rejection struct {
	amount int
	reason string
}

// Syncer keeps state between passes. RunPass must not be called concurrently.
type Syncer struct {
	opt   Options
	wb    *wb.Client
	store *status.Store
	note  notify.Notifier
	log   *slog.Logger

	mu        sync.Mutex
	confirmed bool
	trigger   chan struct{}

	ready       bool
	catalog     *catalog.Catalog
	lastSent    map[int64]int // what WB has, as far as we know (sent by us or seen at reconcile)
	rejected    map[int64]rejection
	lastRows    int
	reconciled  time.Time
	notInFile   []status.StockRef
	notInFileAt time.Time
	active      map[string]string // alert key -> kind we already notified about
	unstable    int
	wbFails     int

	in *passInput // set by Group before every pass; nil: standalone syncer
}

// passInput is what a Group reads once per pass for all warehouses.
type passInput struct {
	file      *stockfile.File
	fileErr   error
	sole      bool // the only managed warehouse: an old-format file belongs to it
	extra     []stockfile.Issue
	orders    *orders.Snapshot
	ordersErr error
}

// New creates a syncer.
func New(opt Options, client *wb.Client, store *status.Store, n notify.Notifier, log *slog.Logger) *Syncer {
	if opt.BatchSize <= 0 || opt.BatchSize > wb.MaxStocksPerRequest {
		opt.BatchSize = wb.MaxStocksPerRequest
	}
	if opt.MultiBarcode == "" {
		opt.MultiBarcode = "sum"
	}
	if opt.PassTimeout <= 0 {
		opt.PassTimeout = 5 * time.Minute
	}
	if opt.BisectBudget <= 0 {
		opt.BisectBudget = 40
	}
	return &Syncer{
		opt: opt, wb: client, store: store, note: n, log: log,
		trigger:  make(chan struct{}, 1),
		lastSent: map[int64]int{},
		rejected: map[int64]rejection{},
		active:   map[string]string{},
	}
}

// Confirm approves a held-back mass change for the next pass.
func (s *Syncer) Confirm() {
	s.mu.Lock()
	s.confirmed = true
	s.mu.Unlock()
}

// Trigger starts a pass now (if one is not running).
func (s *Syncer) Trigger() {
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

func (s *Syncer) takeConfirm() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.confirmed
	s.confirmed = false
	return c
}

// Run makes a pass every interval until ctx is done. Passes never overlap:
// if one takes longer than the interval, the next starts right after it.
func (s *Syncer) Run(ctx context.Context, interval time.Duration) {
	for {
		start := time.Now()
		s.RunPass(ctx)
		next := start.Add(interval)
		s.store.SetNext(next)
		select {
		case <-ctx.Done():
			return
		case <-s.trigger:
		case <-time.After(time.Until(next)):
		}
	}
}

// RunPass makes one pass and stores its report.
func (s *Syncer) RunPass(ctx context.Context) *status.Report {
	ctx, cancel := context.WithTimeout(ctx, s.opt.PassTimeout)
	defer cancel()
	s.store.SetRunning(true)
	defer s.store.SetRunning(false)

	rep := &status.Report{StartedAt: time.Now(), DryRun: s.opt.DryRun, Issues: []status.ItemIssue{},
		Warehouse: s.opt.WarehouseName, WarehouseID: s.opt.WarehouseID}
	before := s.wb.Requests()
	s.run(ctx, rep)
	rep.FinishedAt = time.Now()
	rep.Counts.Requests = s.wb.Requests() - before
	sortIssues(rep.Issues)
	s.store.SetReport(rep)

	c := rep.Counts
	s.log.Info("проход завершён", "outcome", rep.Outcome, "mode", rep.Mode, "duration", rep.Duration().Round(time.Millisecond).String(),
		"file_rows", c.FileRows, "managed", c.Managed, "planned", c.Planned, "updated", c.Updated, "failed", c.Failed,
		"not_sent", c.NotSent, "skipped", c.Skipped, "not_on_wb", c.NotOnWB, "not_in_file", c.NotInFile,
		"requests", c.Requests, "message", rep.Message)
	for _, i := range rep.Issues {
		if i.Severity == status.SevError && i.Stage != "file" {
			s.log.Error("размер не обновлён", "chrt_id", i.ChrtID, "vendor_code", i.VendorCode, "size", i.Size,
				"barcode", i.Barcode, "stage", i.Stage, "reason", i.Reason)
		}
	}
	return rep
}

func (s *Syncer) run(ctx context.Context, rep *status.Report) {
	// 1. The file comes first: if it is not usable, WB is not touched at all.
	f, err := s.readFile()
	if err == nil && s.lastRows > 0 && s.opt.MinRowsShare > 0 &&
		float64(f.DataRows) < s.opt.MinRowsShare*float64(s.lastRows) {
		err = fmt.Errorf("%w: в файле %d строк, а в прошлый раз было %d — похоже, выгрузка оборвалась",
			stockfile.ErrBroken, f.DataRows, s.lastRows)
	}
	if err != nil {
		s.fileProblem(ctx, rep, err)
		return
	}
	s.unstable = 0
	s.lastRows = f.DataRows
	s.clearAlert(ctx, "file", "Файл остатков снова в порядке, синхронизация продолжается.")
	rep.File = &status.FileInfo{Path: f.Path, Size: f.Size, ModTime: f.ModTime, Rows: f.DataRows}
	rep.Counts.FileRows = f.DataRows
	if s.opt.StaleAfter > 0 && time.Since(f.ModTime) > s.opt.StaleAfter {
		s.setAlert(ctx, "stale", "stale", "warning", fmt.Sprintf(
			"Файл остатков не обновлялся с %s. Возможно, складская программа перестала выгружать данные — на WB уходят старые остатки.",
			f.ModTime.Format(timeFmt)), true)
	} else {
		s.clearAlert(ctx, "stale", "Файл остатков снова обновляется.")
	}

	// 2. WB: warehouse check and the barcode -> size map.
	if err := s.ensureReady(ctx); err != nil {
		s.wbProblem(ctx, rep, err)
		return
	}
	if err := s.ensureCatalog(ctx, rep); err != nil {
		s.wbProblem(ctx, rep, err)
		return
	}
	s.addFileIssues(f, rep)
	if s.in != nil && len(s.in.extra) > 0 {
		s.addFileIssues(&stockfile.File{Issues: s.in.extra}, rep)
	}
	d := s.buildDesired(f, rep)
	if s.in != nil {
		if s.in.ordersErr != nil {
			s.wbProblem(ctx, rep, fmt.Errorf("не удалось прочитать сборочные задания (%w) — остатки не отправляю: "+
				"без них WB может продать то, что уже заказано", s.in.ordersErr))
			return
		}
		s.subtractOrders(d, rep)
	}
	if n := countSev(rep.Issues, status.SevError); n > 0 {
		s.setAlert(ctx, "rows", "rows", "warning", fmt.Sprintf(
			"Часть товаров не обновляется из-за ошибок в данных (%d) — список на странице статуса.", n), true)
	} else {
		s.clearAlert(ctx, "rows", "")
	}

	// 3. What to change. At start (and every ReconcileInterval) we compare
	// with what is really on WB; in between, with what we sent last time,
	// so a size is re-sent only when the file value changes.
	reconcile := s.reconciled.IsZero() ||
		(s.opt.ReconcileInterval > 0 && time.Since(s.reconciled) >= s.opt.ReconcileInterval)
	var onWB map[int64]int
	if reconcile {
		rep.Mode = "reconcile"
		cur, err := s.readStocks(ctx, s.catalog.ChrtIDs())
		if err != nil {
			s.wbProblem(ctx, rep, fmt.Errorf("не удалось прочитать текущие остатки: %w", err))
			return
		}
		onWB = cur
		s.rejected = map[int64]rejection{}
		s.collectNotInFile(d, cur)
	} else {
		rep.Mode = "incremental"
	}
	rep.NotInFile = s.notInFile
	rep.Counts.NotInFile = len(s.notInFile)
	if !s.notInFileAt.IsZero() {
		t := s.notInFileAt
		rep.NotInFileAt = &t
	}

	known := func(id int64) (int, bool) {
		if reconcile {
			return onWB[id], true // no record on WB means 0
		}
		v, ok := s.lastSent[id]
		return v, ok
	}
	var plan []wb.Stock
	for _, id := range sortedIDs(d.amount) {
		amt := d.amount[id]
		if v, ok := known(id); ok && v == amt {
			s.lastSent[id] = amt
			continue
		}
		if r, ok := s.rejected[id]; ok && r.amount == amt {
			rep.Issues = append(rep.Issues, s.issue(id, status.SevError, "send",
				"WB отклонил это значение на одном из прошлых проходов: "+r.reason+
					". Повторим при следующей сверке или когда остаток в файле изменится.", &amt, nil))
			rep.Counts.Failed++
			continue
		}
		plan = append(plan, wb.Stock{ChrtID: id, Amount: amt})
	}
	rep.Counts.Planned = len(plan)

	// 4. Mass-change guard.
	confirmed := s.takeConfirm()
	summary := s.summarize(plan, known, len(d.amount))
	if s.tripped(summary) {
		if !confirmed {
			rep.Outcome = status.OutcomeConfirm
			rep.Plan = summary
			rep.Message = fmt.Sprintf("Проход изменил бы %d из %d размеров (из них обнулил бы %d). Это больше допустимой доли, "+
				"поэтому ничего не отправлено — нужно подтверждение.", summary.Changes, summary.Managed, summary.Zeroing)
			s.setAlert(ctx, "guard", "guard", "warning", rep.Message+
				" Подтвердить: кнопка на странице статуса или запуск с флагом -confirm.", true)
			return
		}
		rep.Message = "Массовое изменение подтверждено вручную."
	}
	s.clearAlert(ctx, "guard", "")

	if s.opt.DryRun {
		rep.Outcome = status.OutcomeDryRun
		rep.Plan = summary
		rep.Message = joinMsg(rep.Message, "Пробный режим (DRY_RUN): ничего не отправлено.")
		return
	}

	// 5. Send, then read back and compare.
	res := s.send(ctx, plan)
	s.verify(ctx, rep, plan, res)

	switch {
	case res.fatal != nil:
		s.wbProblem(ctx, rep, res.fatal)
		if rep.Counts.Updated > 0 {
			rep.Outcome = status.OutcomePartial
		}
		return
	case rep.Counts.Failed+rep.Counts.NotSent > 0:
		rep.Outcome = status.OutcomePartial
		s.setAlert(ctx, "items", "items", "warning", fmt.Sprintf(
			"Не все товары обновились на WB (ошибок: %d, отложено: %d). Список на странице статуса.",
			rep.Counts.Failed, rep.Counts.NotSent), true)
	default:
		rep.Outcome = status.OutcomeOK
		s.clearAlert(ctx, "items", "Все товары снова обновляются на WB без ошибок.")
	}
	s.wbFails = 0
	s.clearAlert(ctx, "wb", "Связь с WB восстановлена, остатки обновляются.")
	if reconcile {
		s.reconciled = time.Now()
	}
}

// readFile returns this warehouse's part of the stocks file.
func (s *Syncer) readFile() (*stockfile.File, error) {
	var f *stockfile.File
	var err error
	sole := true
	if s.in != nil {
		f, err, sole = s.in.file, s.in.fileErr, s.in.sole
	} else {
		f, err = stockfile.Read(s.opt.StocksFile, s.opt.Settle, s.opt.FilePolicy)
	}
	if err != nil {
		return nil, err
	}
	if f.Warehouses == nil {
		if !sole {
			return nil, fmt.Errorf("%w: в файле нет колонки «склад», а складов настроено несколько — непонятно, чьи это остатки", stockfile.ErrBroken)
		}
		return f, nil
	}
	p := f.Part(s.opt.WarehouseName)
	if p == nil {
		return nil, fmt.Errorf("%w: в выгрузке нет строк склада «%s» (в файле склады: %s; соответствие задаёт WB_WAREHOUSES)",
			stockfile.ErrEmpty, s.opt.WarehouseName, strings.Join(f.WarehouseNames(), ", "))
	}
	return p, nil
}

// subtractOrders: desired = file amount - active orders of this warehouse, not below 0.
func (s *Syncer) subtractOrders(d desired, rep *status.Report) {
	snap := s.in.orders
	active, other := snap.Count(s.opt.WarehouseID)
	rep.Counts.ActiveOrders, rep.Counts.OtherOrders = active, other
	byChrt := snap.ActiveByChrt(s.opt.WarehouseID)
	for _, id := range chrtKeys(byChrt) {
		list := byChrt[id]
		n := len(list)
		ids := joinIDs(list)
		amt, ok := d.amount[id]
		switch {
		case id == 0:
			rep.Counts.NotReserved += n
			rep.Issues = append(rep.Issues, status.ItemIssue{Severity: status.SevWarning, Stage: "orders", Reason: fmt.Sprintf(
				"активные задания %s без chrtId — не знаем размер, не вычитаем", ids)})
			continue
		case !ok:
			rep.Counts.NotReserved += n
			why := "размера нет в файле — его остаток не трогаем"
			if d.skipped[id] {
				why = "значение в файле ошибочное — размер не обновляем"
			}
			rep.Issues = append(rep.Issues, s.issue(id, status.SevWarning, "orders", fmt.Sprintf(
				"активные задания %s не вычтены: %s", ids, why), nil, nil))
			continue
		}
		left := max(amt-n, 0)
		d.amount[id] = left
		rep.Counts.Reserved += amt - left
		if amt < n {
			rep.Counts.NotReserved += n - amt
			rep.Issues = append(rep.Issues, s.issue(id, status.SevWarning, "orders", fmt.Sprintf(
				"в файле %d, в активных заданиях %d (%s) — заданий больше, чем товара в файле; на WB 0", amt, n, ids), &left, nil))
			continue
		}
		rep.Issues = append(rep.Issues, s.issue(id, status.SevInfo, "orders", fmt.Sprintf(
			"в файле %d, в активных сборочных заданиях %d (%s) — на WB %d", amt, n, ids, left), &left, nil))
	}
}

func chrtKeys(m map[int64][]int64) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func joinIDs(ids []int64) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = fmt.Sprint(id)
	}
	return strings.Join(s, ", ")
}

type desired struct {
	amount  map[int64]int  // size -> amount to have on WB
	skipped map[int64]bool // size is in the file, but its value is unusable
}

func (s *Syncer) buildDesired(f *stockfile.File, rep *status.Report) desired {
	d := desired{amount: map[int64]int{}, skipped: map[int64]bool{}}
	groups := map[int64][]*stockfile.Entry{}
	barcodes := make([]string, 0, len(f.Entries))
	for bc := range f.Entries {
		barcodes = append(barcodes, bc)
	}
	sort.Strings(barcodes)

	for _, bc := range barcodes {
		e := f.Entries[bc]
		if ids, amb := s.catalog.Ambiguous[bc]; amb {
			rep.Issues = append(rep.Issues, status.ItemIssue{Severity: status.SevError, Stage: "catalog", Barcode: bc,
				Line: e.Lines[0], FileValue: e.Raw,
				Reason: fmt.Sprintf("на WB этот баркод есть у нескольких размеров %v — не обновляем ни один", ids)})
			continue
		}
		it := s.catalog.ByBarcode[bc]
		if it == nil {
			ref := status.StockRef{Barcode: bc, Line: e.Lines[0]}
			if e.Valid {
				ref.Amount = ptr(e.Amount)
			}
			rep.NotOnWB = append(rep.NotOnWB, ref)
			continue
		}
		groups[it.ChrtID] = append(groups[it.ChrtID], e)
	}
	sort.Slice(rep.NotOnWB, func(i, j int) bool { return rep.NotOnWB[i].Line < rep.NotOnWB[j].Line })

	for id, es := range groups {
		var bad []string
		amounts := make([]int, 0, len(es))
		parts := make([]string, 0, len(es))
		for _, e := range es {
			if !e.Valid {
				bad = append(bad, e.Barcode)
			}
			amounts = append(amounts, e.Amount)
			parts = append(parts, fmt.Sprintf("%s = %s", e.Barcode, e.Raw))
		}
		if len(bad) > 0 {
			d.skipped[id] = true
			if len(es) > 1 {
				rep.Issues = append(rep.Issues, s.issue(id, status.SevError, "file", fmt.Sprintf(
					"у размера %d баркода (%s), значение у %s некорректно — размер не обновляем",
					len(es), strings.Join(parts, "; "), strings.Join(bad, ", ")), nil, nil))
			}
			continue
		}
		if len(es) == 1 {
			d.amount[id] = es[0].Amount
			continue
		}
		amt, ok := stockfile.Combine(s.opt.MultiBarcode, amounts)
		if !ok {
			d.skipped[id] = true
			rep.Issues = append(rep.Issues, s.issue(id, status.SevError, "file", fmt.Sprintf(
				"у размера %d баркода (%s) — MULTI_BARCODE_POLICY=skip, размер не обновляем",
				len(es), strings.Join(parts, "; ")), nil, nil))
			continue
		}
		d.amount[id] = amt
		rep.Issues = append(rep.Issues, s.issue(id, status.SevInfo, "file", fmt.Sprintf(
			"у размера %d баркода (%s) — на WB один остаток: %d (MULTI_BARCODE_POLICY=%s)",
			len(es), strings.Join(parts, "; "), amt, s.opt.MultiBarcode), &amt, nil))
	}
	rep.Counts.Managed = len(d.amount)
	rep.Counts.Skipped = len(d.skipped)
	rep.Counts.NotOnWB = len(rep.NotOnWB)
	return d
}

// addFileIssues turns row problems into page lines with article and size.
func (s *Syncer) addFileIssues(f *stockfile.File, rep *status.Report) {
	for _, is := range f.Issues {
		ii := status.ItemIssue{Severity: string(is.Severity), Stage: "file", Barcode: is.Barcode,
			Line: is.Line, FileValue: is.Raw, Reason: is.Message}
		if it := s.catalog.ByBarcode[is.Barcode]; it != nil {
			ii.ChrtID, ii.VendorCode, ii.Size = it.ChrtID, it.VendorCode, it.TechSize
			if e := f.Entries[is.Barcode]; e != nil && e.Valid {
				ii.Sent = ptr(e.Amount) // the corrected value that goes to WB
			}
		} else if ids, amb := s.catalog.Ambiguous[is.Barcode]; amb {
			ii.Reason += fmt.Sprintf(" (на WB баркод есть у нескольких размеров %v)", ids)
		} else if is.Barcode != "" {
			ii.Reason += " (этого баркода нет на WB)"
		}
		rep.Issues = append(rep.Issues, ii)
	}
}

func (s *Syncer) collectNotInFile(d desired, cur map[int64]int) {
	s.notInFile = nil
	for _, id := range s.catalog.ChrtIDs() {
		if _, ok := d.amount[id]; ok || d.skipped[id] {
			continue
		}
		if amt := cur[id]; amt > 0 {
			it := s.catalog.ByChrt[id]
			s.notInFile = append(s.notInFile, status.StockRef{ChrtID: id, VendorCode: it.VendorCode, Size: it.TechSize,
				Barcode: strings.Join(it.Barcodes, ", "), Amount: ptr(amt)})
		}
	}
	s.notInFileAt = time.Now()
}

func (s *Syncer) summarize(plan []wb.Stock, known func(int64) (int, bool), managed int) *status.Plan {
	p := &status.Plan{Managed: managed, Changes: len(plan),
		MaxChangeShare: s.opt.GuardMaxChangeShare, MaxZeroShare: s.opt.GuardMaxZeroShare}
	for _, it := range plan {
		from, ok := known(it.ChrtID)
		if it.Amount == 0 && ok && from > 0 {
			p.Zeroing++
		}
		if len(p.Sample) < 50 {
			c := status.Change{ChrtID: it.ChrtID, To: it.Amount}
			if ok {
				c.From = ptr(from)
			}
			if ci := s.catalog.ByChrt[it.ChrtID]; ci != nil {
				c.VendorCode, c.Size = ci.VendorCode, ci.TechSize
			}
			p.Sample = append(p.Sample, c)
		}
	}
	return p
}

func (s *Syncer) tripped(p *status.Plan) bool {
	if p.Managed == 0 || p.Changes < s.opt.GuardMinItems {
		return false
	}
	m := float64(p.Managed)
	return float64(p.Changes)/m > s.opt.GuardMaxChangeShare || float64(p.Zeroing)/m > s.opt.GuardMaxZeroShare
}

func (s *Syncer) ensureReady(ctx context.Context) error {
	if s.ready {
		return nil
	}
	if si, err := s.wb.SellerInfo(ctx); err == nil {
		s.store.SetSeller(si.Name)
	} else {
		var ae *wb.APIError
		if errors.As(err, &ae) && ae.Auth() {
			return err
		}
		s.log.Warn("не удалось получить данные продавца (common API)", "error", err)
	}
	whs, err := s.wb.Warehouses(ctx)
	if err != nil {
		return fmt.Errorf("список складов: %w", err)
	}
	var found *wb.Warehouse
	var names []string
	for i := range whs {
		names = append(names, fmt.Sprintf("%d «%s»", whs[i].ID, whs[i].Name))
		if whs[i].ID == s.opt.WarehouseID {
			found = &whs[i]
		}
	}
	if found == nil {
		return &ConfigError{Msg: fmt.Sprintf("склад %d не найден в кабинете. Доступные склады: %s. Укажите нужный в WB_WAREHOUSE_ID.",
			s.opt.WarehouseID, strings.Join(names, ", "))}
	}
	if found.IsDeleting {
		return &ConfigError{Msg: fmt.Sprintf("склад %d «%s» удаляется — работать с ним нельзя", found.ID, found.Name)}
	}
	if found.DeliveryType != 1 {
		s.log.Warn("у склада необычный тип доставки, ожидали 1 (FBS)", "warehouse", found.ID, "deliveryType", found.DeliveryType)
	}
	s.store.SetWarehouse(fmt.Sprintf("%s (%d)", found.Name, found.ID))
	s.log.Info("склад проверен", "id", found.ID, "name", found.Name, "deliveryType", found.DeliveryType)
	s.ready = true
	return nil
}

func (s *Syncer) ensureCatalog(ctx context.Context, rep *status.Report) error {
	if s.catalog != nil && time.Since(s.catalog.LoadedAt) < s.opt.CatalogRefresh {
		return nil
	}
	cat, err := catalog.Load(ctx, s.wb)
	if err != nil {
		if s.catalog != nil {
			rep.Message = joinMsg(rep.Message, fmt.Sprintf("Каталог WB обновить не удалось (%v), используем загруженный в %s.",
				err, s.catalog.LoadedAt.Format(timeFmt)))
			return nil
		}
		return err
	}
	s.catalog = cat
	s.log.Info("каталог WB загружен", "cards", cat.Cards, "sizes", len(cat.ByChrt), "barcodes", len(cat.ByBarcode),
		"ambiguous", len(cat.Ambiguous))
	return nil
}

func (s *Syncer) readStocks(ctx context.Context, ids []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(ids))
	for i := 0; i < len(ids); i += wb.MaxStocksPerRequest {
		chunk := ids[i:min(i+wb.MaxStocksPerRequest, len(ids))]
		st, err := s.wb.GetStocks(ctx, s.opt.WarehouseID, chunk)
		if err != nil {
			return nil, err
		}
		for _, x := range st {
			// The sandbox returns sizes with two barcodes twice.
			if prev, ok := out[x.ChrtID]; ok && prev != x.Amount {
				s.log.Warn("WB вернул один размер дважды с разными остатками", "chrt_id", x.ChrtID, "first", prev, "second", x.Amount)
				continue
			}
			out[x.ChrtID] = x.Amount
		}
	}
	return out, nil
}

func (s *Syncer) fileProblem(ctx context.Context, rep *status.Report, err error) {
	rep.Outcome = status.OutcomeFile
	kind, level, notifyNow := "broken", "error", true
	switch {
	case errors.Is(err, stockfile.ErrMissing):
		kind = "missing"
	case errors.Is(err, stockfile.ErrEmpty):
		kind = "empty"
	case errors.Is(err, stockfile.ErrUnstable):
		// The warehouse program may be writing the file right now; worth a
		// message only if it keeps happening.
		kind, level = "unstable", "warning"
		s.unstable++
		notifyNow = s.unstable >= 3
	}
	rep.Message = fmt.Sprintf("Проблема с файлом остатков: %v. Остатки на WB не меняю.", err)
	s.setAlert(ctx, "file", kind, level, rep.Message, notifyNow)
}

func (s *Syncer) wbProblem(ctx context.Context, rep *status.Report, err error) {
	rep.Outcome = status.OutcomeWB
	rep.Message = joinMsg(rep.Message, err.Error())
	s.wbFails++
	kind, notifyNow := "unavailable", s.wbFails >= 3
	msg := "WB не отвечает или отвечает ошибкой: " + err.Error() + ". Остатки не обновляются."
	var ae *wb.APIError
	var ce *ConfigError
	switch {
	case errors.As(err, &ae) && ae.Auth():
		kind, notifyNow = "auth", true
		msg = "WB отказал в доступе (HTTP " + fmt.Sprint(ae.Status) + "): проверьте токен WB_TOKEN. Остатки не обновляются."
	case errors.As(err, &ce), errors.Is(err, wb.ErrForeignWarehouse):
		kind, notifyNow = "config", true
		msg = "Ошибка настройки: " + err.Error()
	}
	s.setAlert(ctx, "wb", kind, "error", msg, notifyNow)
}

// setAlert shows a banner; the person is notified once per kind of problem,
// not on every pass.
func (s *Syncer) setAlert(ctx context.Context, key, kind, level, msg string, notifyNow bool) {
	s.store.SetAlert(key, level, msg)
	if !notifyNow || s.active[key] == kind {
		return
	}
	s.active[key] = kind
	s.notify(ctx, msg)
}

func (s *Syncer) clearAlert(ctx context.Context, key, resolved string) {
	s.store.ClearAlert(key)
	if _, ok := s.active[key]; !ok {
		return
	}
	delete(s.active, key)
	if resolved != "" {
		s.notify(ctx, resolved)
	}
}

func (s *Syncer) notify(ctx context.Context, msg string) {
	if s.note == nil {
		return
	}
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	prefix := "wbserv: "
	if s.opt.WarehouseName != "" {
		prefix = "wbserv [" + s.opt.WarehouseName + "]: "
	}
	_ = s.note.Notify(nctx, prefix+msg)
}

func (s *Syncer) issue(id int64, sev, stage, reason string, sent, onWB *int) status.ItemIssue {
	ii := status.ItemIssue{Severity: sev, Stage: stage, ChrtID: id, Reason: reason, Sent: sent, OnWB: onWB}
	if s.catalog != nil {
		if it := s.catalog.ByChrt[id]; it != nil {
			ii.VendorCode, ii.Size, ii.Barcode = it.VendorCode, it.TechSize, strings.Join(it.Barcodes, ", ")
		}
	}
	return ii
}

const timeFmt = "02.01.2006 15:04:05 MST"

func ptr(v int) *int { return &v }

func joinMsg(a, b string) string {
	if a == "" {
		return b
	}
	return a + " " + b
}

func sortedIDs(m map[int64]int) []int64 {
	ids := make([]int64, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func countSev(is []status.ItemIssue, sev string) int {
	n := 0
	for _, i := range is {
		if i.Severity == sev {
			n++
		}
	}
	return n
}

func sortIssues(is []status.ItemIssue) {
	rank := map[string]int{status.SevError: 0, status.SevWarning: 1, status.SevInfo: 2}
	sort.SliceStable(is, func(i, j int) bool {
		a, b := is[i], is[j]
		if rank[a.Severity] != rank[b.Severity] {
			return rank[a.Severity] < rank[b.Severity]
		}
		if a.VendorCode != b.VendorCode {
			return a.VendorCode < b.VendorCode
		}
		if a.Size != b.Size {
			return a.Size < b.Size
		}
		return a.Line < b.Line
	})
}
