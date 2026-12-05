package marking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariramp/wbserv/internal/catalog"
	"github.com/ariramp/wbserv/internal/notify"
	"github.com/ariramp/wbserv/internal/orders"
	"github.com/ariramp/wbserv/internal/status"
	"github.com/ariramp/wbserv/internal/wb"
)

// Options of the marker.
type Options struct {
	CodesFile         string
	MarkedVendorCodes []string // marked even if WB does not list sgtin in requiredMeta
	SupplyName        string   // supply name prefix; the warehouse id is appended
	StateFile         string   // supply ids we created (WB sandbox cannot list supplies)
	Warehouses        []int64  // managed warehouses
	DryRun            bool
}

// Client is the part of the WB client the marker needs.
type Client interface {
	OrdersMeta(ctx context.Context, ids []int64) ([]wb.OrderMeta, error)
	CreateSupply(ctx context.Context, warehouseID int64, name string) (string, error)
	AddOrdersToSupply(ctx context.Context, warehouseID int64, supplyID string, orderIDs []int64) error
	SetSGTIN(ctx context.Context, warehouseID, orderID int64, code string) error
}

// Marker handles marked orders once per pass. Not safe for concurrent passes.
type Marker struct {
	opt     Options
	wb      Client
	board   *status.Board
	note    notify.Notifier
	log     *slog.Logger
	alerted map[string]bool
}

// New creates a marker.
func New(opt Options, c Client, board *status.Board, n notify.Notifier, log *slog.Logger) *Marker {
	if opt.SupplyName == "" {
		opt.SupplyName = "wbserv маркировка"
	}
	return &Marker{opt: opt, wb: c, board: board, note: n, log: log, alerted: map[string]bool{}}
}

type state struct {
	Supplies map[string]savedSupply `json:"supplies"` // warehouse id -> supply
}

type savedSupply struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

type item struct {
	o        wb.Order
	st       wb.OrderStatus
	row      *status.MarkedOrder
	have     string // sgtin already on WB
	decision string // WB's decision on the sgtin key: filled | required | invalid | ...
	sent     string // code attached in this pass, to be read back
	inSup    bool   // confirm on WB, or added by us in this pass
	addFail  bool
}

// Pass handles marked orders using a fresh snapshot of orders.
func (m *Marker) Pass(ctx context.Context, snap *orders.Snapshot, ordersErr error, cat *catalog.Catalog) {
	rep := &status.MarkingReport{StartedAt: time.Now(), DryRun: m.opt.DryRun, Errors: []string{},
		Supplies: []status.SupplyInfo{}, Orders: []status.MarkedOrder{}, Codes: []status.MarkingCodeRow{}}
	defer func() {
		m.board.SetMarking(rep)
		m.log.Info("маркировка", "orders", len(rep.Orders), "errors", len(rep.Errors), "message", rep.Message)
	}()
	fail := func(key, msg string) {
		rep.Errors = append(rep.Errors, msg)
		m.alert(ctx, key, msg)
	}
	if ordersErr != nil || snap == nil {
		rep.Message = "Сборочные задания не прочитаны — маркировку пропускаем до следующего прохода."
		return
	}

	allowed := map[int64]bool{}
	for _, id := range m.opt.Warehouses {
		allowed[id] = true
	}
	marked := map[string]bool{}
	for _, v := range m.opt.MarkedVendorCodes {
		marked[v] = true
	}

	// 1. Marked active orders of our warehouses.
	var items []*item
	for _, o := range snap.Orders {
		st, ok := snap.Status[o.ID]
		if !allowed[o.WarehouseID] || !ok || !orders.Active(st) {
			continue
		}
		if !o.Requires("sgtin") && !marked[o.Article] {
			continue
		}
		marked[o.Article] = true
		row := &status.MarkedOrder{OrderID: o.ID, WarehouseID: o.WarehouseID, Article: o.Article,
			Barcode: strings.Join(o.Skus, ", "), Status: st.SupplierStatus + "/" + st.WbStatus}
		if cat != nil {
			if ci := cat.ByChrt[o.ChrtID]; ci != nil {
				row.Size = ci.TechSize
			}
		}
		items = append(items, &item{o: o, st: st, row: row, inSup: st.SupplierStatus == "confirm"})
	}

	// 2. Codes from the file, checked against the catalog.
	codes, err := LoadCodes(m.opt.CodesFile)
	if err != nil {
		fail("codes-file", err.Error())
	}
	for i := range codes {
		c := &codes[i]
		if c.Err != "" || cat == nil {
			continue
		}
		ci := cat.ByBarcode[c.Barcode]
		switch {
		case ci == nil:
			c.Err = fmt.Sprintf("баркода %s нет в каталоге WB — код не используем", c.Barcode)
		case !marked[ci.VendorCode]:
			c.Err = fmt.Sprintf("%s размер %s — не маркированный товар, код не используем", ci.VendorCode, ci.TechSize)
		}
	}

	// 3. What WB already has: codes attached to our orders.
	used := map[string]int64{}    // code key -> order
	planned := map[string]bool{} // dry run: codes that would be attached
	if len(items) > 0 {
		ids := make([]int64, len(items))
		for i, it := range items {
			ids[i] = it.o.ID
		}
		metas, err := m.wb.OrdersMeta(ctx, ids)
		if err != nil {
			rep.Message = "Метаданные заданий не прочитаны (" + err.Error() + ") — ничего не меняем до следующего прохода."
			m.fillCodes(rep, codes, used, planned, cat)
			return
		}
		byID := map[int64]wb.OrderMeta{}
		for _, mt := range metas {
			byID[mt.ID] = mt
		}
		for _, it := range items {
			d := sgtinDetail(byID[it.o.ID])
			it.decision = d.Decision
			if d.Value != nil && *d.Value != "" {
				it.have = *d.Value
				used[Key(it.have)] = it.o.ID
			}
		}
	}

	// 4. Per warehouse: put new marked orders into our supply.
	st, stErr := m.loadState()
	byWH := map[int64][]*item{}
	var whs []int64
	for _, it := range items {
		if _, ok := byWH[it.o.WarehouseID]; !ok {
			whs = append(whs, it.o.WarehouseID)
		}
		byWH[it.o.WarehouseID] = append(byWH[it.o.WarehouseID], it)
	}
	sort.Slice(whs, func(i, j int) bool { return whs[i] < whs[j] })
	for _, wh := range whs {
		var fresh []*item
		for _, it := range byWH[wh] {
			if !it.inSup {
				fresh = append(fresh, it)
			}
		}
		if len(fresh) == 0 {
			continue
		}
		key := strconv.FormatInt(wh, 10)
		sup := st.Supplies[key]
		switch {
		case stErr != nil:
			// Without the state we could create a second supply: better stop.
			for _, it := range fresh {
				it.addFail = true
			}
			fail("state", "Файл состояния поставок не читается ("+stErr.Error()+") — новые маркированные задания не добавляем в поставку.")
			continue
		case sup.ID == "" && m.opt.DryRun:
			rep.Supplies = append(rep.Supplies, status.SupplyInfo{WarehouseID: wh, Note: "будет создана: «" + m.supplyName(wh) + "»"})
		case sup.ID == "":
			id, err := m.wb.CreateSupply(ctx, wh, m.supplyName(wh))
			if err != nil {
				for _, it := range fresh {
					it.addFail = true
				}
				fail("supply-"+key, fmt.Sprintf("Склад %d: поставку создать не удалось: %v", wh, err))
				continue
			}
			sup = savedSupply{ID: id, Name: m.supplyName(wh), CreatedAt: time.Now()}
			st.Supplies[key] = sup
			if err := m.saveState(st); err != nil {
				fail("state-save", fmt.Sprintf("Поставка %s создана, но не записана в %s: %v — запишите id вручную, иначе после перезапуска будет создана вторая",
					id, m.opt.StateFile, err))
			}
			rep.Supplies = append(rep.Supplies, status.SupplyInfo{WarehouseID: wh, ID: id, Note: "создана в этом проходе"})
		default:
			rep.Supplies = append(rep.Supplies, status.SupplyInfo{WarehouseID: wh, ID: sup.ID, Note: "открыта, создана " + sup.CreatedAt.Format("02.01.2006 15:04")})
		}
		for i := 0; i < len(fresh); i += wb.MaxSupplyAddsPerCall {
			chunk := fresh[i:min(i+wb.MaxSupplyAddsPerCall, len(fresh))]
			ids := make([]int64, len(chunk))
			for j, it := range chunk {
				ids[j] = it.o.ID
			}
			if m.opt.DryRun {
				for _, it := range chunk {
					it.row.Action = "будет добавлено в поставку"
					it.inSup = true
				}
				continue
			}
			if err := m.wb.AddOrdersToSupply(ctx, wh, sup.ID, ids); err != nil {
				for _, it := range chunk {
					it.addFail = true
					it.row.Error = "в поставку " + sup.ID + " не добавлено: " + err.Error()
					fail(fmt.Sprintf("add-%d", it.o.ID), fmt.Sprintf("Задание %d (%s): %s", it.o.ID, it.o.Article, it.row.Error))
				}
				continue
			}
			for _, it := range chunk {
				it.row.Action = "добавлено в поставку " + sup.ID
				it.inSup = true
			}
		}
	}

	// 5. Attach a code with the same barcode to every order without one.
	for _, it := range items {
		row := it.row
		if it.have != "" {
			row.Code = Display(it.have)
			row.Action = joinAction(row.Action, "код уже закреплён (decision="+it.decision+")")
			if it.decision == "invalid" {
				row.Error = "WB отклонил закреплённый код (decision=invalid) — задание не уедет, нужен другой код"
				fail(fmt.Sprintf("invalid-%d", it.o.ID), fmt.Sprintf("Задание %d (%s %s): %s.", it.o.ID, it.o.Article, row.Size, row.Error))
			}
			continue
		}
		if !it.inSup {
			if row.Error == "" {
				row.Error = "задание не в поставке — код не закрепляем"
			}
			continue
		}
		c := pick(codes, used, it.o.Skus)
		if c == nil {
			row.Error = "нет подходящего кода маркировки (баркод " + row.Barcode + ") — задание в поставке без кода, WB его не примет к отгрузке"
			fail(fmt.Sprintf("nocode-%d", it.o.ID), fmt.Sprintf("Задание %d (%s %s, баркод %s): %s.", it.o.ID, it.o.Article, row.Size, row.Barcode,
				"нет подходящего кода маркировки — задание в поставке без кода"))
			continue
		}
		if m.opt.DryRun {
			used[Key(c.Value)] = it.o.ID
			planned[Key(c.Value)] = true
			row.Code = Display(c.Value)
			row.Action = joinAction(row.Action, "будет закреплён код")
			continue
		}
		if err := m.wb.SetSGTIN(ctx, it.o.WarehouseID, it.o.ID, c.Value); err != nil {
			row.Error = "код не закреплён: " + err.Error()
			fail(fmt.Sprintf("sgtin-%d", it.o.ID), fmt.Sprintf("Задание %d (%s): %s", it.o.ID, it.o.Article, row.Error))
			continue
		}
		used[Key(c.Value)] = it.o.ID
		it.sent = c.Value
		row.Code = Display(c.Value)
		row.Action = joinAction(row.Action, "код отправлен")
	}
	m.verify(ctx, items, fail)
	for _, it := range items {
		rep.Orders = append(rep.Orders, *it.row)
	}
	m.fillCodes(rep, codes, used, planned, cat)
	for _, c := range codes {
		if c.Err != "" {
			fail("code-"+Key(c.Value), fmt.Sprintf("Код маркировки в строке %d: %s.", c.Line, c.Err))
		}
	}
	switch {
	case len(items) == 0:
		rep.Message = "Активных заданий с маркированными товарами нет."
	case m.opt.DryRun:
		rep.Message = "Пробный режим (DRY_RUN): поставки, задания и коды не менялись — показано, что было бы сделано."
	}
}

// verify reads metadata back after attaching codes: WB may answer 204 and
// still not keep the code, or keep it and mark it invalid.
func (m *Marker) verify(ctx context.Context, items []*item, fail func(key, msg string)) {
	var sent []*item
	for _, it := range items {
		if it.sent != "" {
			sent = append(sent, it)
		}
	}
	if len(sent) == 0 {
		return
	}
	ids := make([]int64, len(sent))
	for i, it := range sent {
		ids[i] = it.o.ID
	}
	metas, err := m.wb.OrdersMeta(ctx, ids)
	if err != nil {
		for _, it := range sent {
			it.row.Error = "код отправлен, но проверить его не удалось: " + err.Error() + " — проверим на следующем проходе"
		}
		fail("verify", "Коды маркировки отправлены, но проверить их не удалось: "+err.Error())
		return
	}
	byID := map[int64]wb.OrderMeta{}
	for _, mt := range metas {
		byID[mt.ID] = mt
	}
	for _, it := range sent {
		d := sgtinDetail(byID[it.o.ID])
		key := fmt.Sprintf("verify-%d", it.o.ID)
		switch {
		case d.Value == nil || *d.Value == "":
			it.row.Error = "WB ответил успешно, но код не сохранил (decision=" + d.Decision + ") — повторим на следующем проходе"
		case *d.Value != it.sent:
			it.row.Error = "на WB у задания другой код: " + Display(*d.Value)
		case d.Decision == "invalid":
			key = fmt.Sprintf("invalid-%d", it.o.ID) // same key as on later passes: one notification
			it.row.Error = "WB отклонил закреплённый код (decision=invalid) — задание не уедет, нужен другой код"
		default:
			it.row.Action = joinAction(it.row.Action, "проверено: decision="+d.Decision)
			continue
		}
		fail(key, fmt.Sprintf("Задание %d (%s %s): %s.", it.o.ID, it.o.Article, it.row.Size, it.row.Error))
	}
}

func sgtinDetail(m wb.OrderMeta) wb.MetaDetail {
	for _, d := range m.MetaDetails {
		if d.Key == "sgtin" {
			return d
		}
	}
	return wb.MetaDetail{Key: "sgtin"}
}

func (m *Marker) fillCodes(rep *status.MarkingReport, codes []Code, used map[string]int64, planned map[string]bool, cat *catalog.Catalog) {
	for _, c := range codes {
		row := status.MarkingCodeRow{Line: c.Line, Code: Display(c.Value), Barcode: c.Barcode, Error: c.Err}
		if cat != nil {
			if ci := cat.ByBarcode[c.Barcode]; ci != nil {
				row.Article, row.Size = ci.VendorCode, ci.TechSize
			}
		}
		switch id, ok := used[Key(c.Value)]; {
		case ok && planned[Key(c.Value)]:
			row.State = fmt.Sprintf("будет закреплён за заданием %d", id)
		case ok:
			row.State = fmt.Sprintf("закреплён за заданием %d", id)
		case c.Err != "":
			row.State = "не используется"
		default:
			row.State = "свободен"
		}
		rep.Codes = append(rep.Codes, row)
	}
}

// pick returns a free usable code whose barcode is one of the order's.
func pick(codes []Code, used map[string]int64, skus []string) *Code {
	for i := range codes {
		c := &codes[i]
		if c.Err != "" {
			continue
		}
		if _, taken := used[Key(c.Value)]; taken {
			continue
		}
		for _, s := range skus {
			if strings.TrimLeft(s, "0") == c.Barcode {
				return c
			}
		}
	}
	return nil
}

func (m *Marker) supplyName(wh int64) string { return fmt.Sprintf("%s %d", m.opt.SupplyName, wh) }

func (m *Marker) loadState() (*state, error) {
	st := &state{Supplies: map[string]savedSupply{}}
	data, err := os.ReadFile(m.opt.StateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(data, st); err != nil {
		return st, fmt.Errorf("%s: %w", m.opt.StateFile, err)
	}
	if st.Supplies == nil {
		st.Supplies = map[string]savedSupply{}
	}
	return st, nil
}

func (m *Marker) saveState(st *state) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.opt.StateFile), 0o755); err != nil {
		return err
	}
	tmp := m.opt.StateFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, m.opt.StateFile)
}

// alert notifies once per problem key (the page shows it on every pass).
func (m *Marker) alert(ctx context.Context, key, msg string) {
	m.log.Error("маркировка: "+msg, "key", key)
	if m.alerted[key] || m.note == nil {
		return
	}
	m.alerted[key] = true
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_ = m.note.Notify(nctx, "wbserv [маркировка]: "+msg)
}

func joinAction(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
