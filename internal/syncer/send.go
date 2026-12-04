package syncer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/ariramp/wbserv/internal/status"
	"github.com/ariramp/wbserv/internal/wb"
)

// sendResult is the fate of every size of the plan.
type sendResult struct {
	accepted map[int64]int    // WB answered 2xx
	failed   map[int64]string // WB rejected the value: retrying the same value is useless
	notSent  map[int64]string // temporary trouble: will be retried on the next pass
	fatal    error            // stop the pass (auth, wrong warehouse, timeout)
	budget   int              // extra requests allowed for finding a bad size
	anonOne  int              // single sizes rejected without WB naming them
}

func (r *sendResult) markFailed(items []wb.Stock, reason string) {
	for _, it := range items {
		r.failed[it.ChrtID] = reason
	}
}

func (r *sendResult) markNotSent(items []wb.Stock, reason string) {
	for _, it := range items {
		if _, f := r.failed[it.ChrtID]; !f {
			r.notSent[it.ChrtID] = reason
		}
	}
}

// send puts the plan to WB in batches of up to 1000 sizes. One request per
// size is impossible within a minute (the sandbox allows ~1 request per
// second), so when WB rejects a batch we still find the exact sizes:
//   - if WB names them in the error, they are marked and the rest is re-sent;
//   - if not, the batch is split in halves until the bad size is isolated.
//
// PUT sets absolute values, so re-sending a size is always safe.
func (s *Syncer) send(ctx context.Context, plan []wb.Stock) *sendResult {
	r := &sendResult{accepted: map[int64]int{}, failed: map[int64]string{}, notSent: map[int64]string{},
		budget: s.opt.BisectBudget}
	for i := 0; i < len(plan); i += s.opt.BatchSize {
		chunk := plan[i:min(i+s.opt.BatchSize, len(plan))]
		if r.fatal != nil {
			r.markNotSent(chunk, "проход прерван: "+r.fatal.Error())
			continue
		}
		s.sendChunk(ctx, chunk, r, 0)
	}
	return r
}

func (s *Syncer) sendChunk(ctx context.Context, items []wb.Stock, r *sendResult, depth int) {
	if depth > 0 {
		if r.budget <= 0 {
			r.markNotSent(items, "WB отклонил пачку, а поиск конкретного товара остановлен: исчерпан лимит запросов "+
				"на проход (BISECT_BUDGET). Продолжим на следующем проходе.")
			return
		}
		r.budget--
	}
	err := s.wb.UpdateStocks(ctx, s.opt.WarehouseID, items)
	if err == nil {
		for _, it := range items {
			r.accepted[it.ChrtID] = it.Amount
		}
		return
	}

	var ae *wb.APIError
	if !errors.As(err, &ae) {
		if errors.Is(err, wb.ErrForeignWarehouse) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			r.fatal = err
		}
		r.markNotSent(items, err.Error())
		return
	}
	switch {
	case ae.Auth() || ae.Status == http.StatusNotFound:
		r.fatal = ae
		r.markNotSent(items, ae.Reason())
		return
	case ae.Temporary():
		r.markNotSent(items, "WB временно недоступен: "+ae.Reason())
		return
	}

	in := map[int64]bool{}
	for _, it := range items {
		in[it.ChrtID] = true
	}
	named := map[int64]bool{}
	for _, id := range ae.ChrtIDs {
		if in[id] {
			named[id] = true
		}
	}
	if len(named) > 0 {
		var bad, rest []wb.Stock
		for _, it := range items {
			if named[it.ChrtID] {
				bad = append(bad, it)
			} else {
				rest = append(rest, it)
			}
		}
		r.markFailed(bad, "WB отклонил: "+ae.Reason())
		if len(rest) > 0 {
			s.sendChunk(ctx, rest, r, depth+1)
		}
		return
	}
	if len(items) == 1 {
		r.markFailed(items, "WB отклонил: "+ae.Reason())
		r.anonOne++
		if r.anonOne >= 3 && len(r.accepted) == 0 {
			// Every single size fails the same way: the problem is the request,
			// not the data. Stop instead of burning the rate limit.
			r.fatal = fmt.Errorf("WB отклоняет каждый товар по отдельности (%s) — похоже, проблема в запросе, а не в данных", ae.Reason())
		}
		return
	}
	mid := len(items) / 2
	s.sendChunk(ctx, items[:mid], r, depth+1)
	if r.fatal != nil {
		r.markNotSent(items[mid:], "проход прерван: "+r.fatal.Error())
		return
	}
	s.sendChunk(ctx, items[mid:], r, depth+1)
}

// verify reads back what WB accepted and records the outcome of every size.
func (s *Syncer) verify(ctx context.Context, rep *status.Report, plan []wb.Stock, res *sendResult) {
	want := make(map[int64]int, len(plan))
	for _, it := range plan {
		want[it.ChrtID] = it.Amount
	}

	if len(res.accepted) > 0 {
		var got map[int64]int
		var verr error
		if s.opt.Verify {
			got, verr = s.readStocks(ctx, sortedIDs(res.accepted))
			if verr != nil {
				rep.Message = joinMsg(rep.Message, "WB принял остатки, но проверить запись не удалось: "+verr.Error()+".")
			}
		}
		for _, id := range sortedIDs(res.accepted) {
			amt := res.accepted[id]
			if !s.opt.Verify || verr != nil || got[id] == amt {
				s.lastSent[id] = amt
				delete(s.rejected, id)
				rep.Counts.Updated++
				continue
			}
			reason := fmt.Sprintf("WB ответил «успешно», но на складе %d вместо %d", got[id], amt)
			s.rejected[id] = rejection{amount: amt, reason: reason}
			rep.Issues = append(rep.Issues, s.issue(id, status.SevError, "verify", reason, ptr(amt), ptr(got[id])))
			rep.Counts.Failed++
		}
	}

	for _, id := range sortedKeys(res.failed) {
		amt := want[id]
		s.rejected[id] = rejection{amount: amt, reason: res.failed[id]}
		rep.Issues = append(rep.Issues, s.issue(id, status.SevError, "send", res.failed[id], ptr(amt), nil))
		rep.Counts.Failed++
	}
	for _, id := range sortedKeys(res.notSent) {
		amt := want[id]
		rep.Issues = append(rep.Issues, s.issue(id, status.SevWarning, "send",
			"не отправлено: "+res.notSent[id]+". Повторим на следующем проходе.", ptr(amt), nil))
		rep.Counts.NotSent++
	}
}

func sortedKeys(m map[int64]string) []int64 {
	ids := make([]int64, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}
