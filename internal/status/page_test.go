package status

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPageShowsEveryWarehouseAndMarking(t *testing.T) {
	a := NewStore(Info{WarehouseID: 156810, Warehouse: "Основной"})
	b := NewStore(Info{WarehouseID: 863112, Warehouse: "Реутов"})
	a.SetReport(&Report{Outcome: OutcomeDryRun, StartedAt: time.Now(), FinishedAt: time.Now(), Plan: &Plan{Managed: 1}})
	board := &Board{Stores: []*Store{a, b}}
	board.SetMarking(&MarkingReport{Orders: []MarkedOrder{{OrderID: 5000001288, Error: "нет подходящего кода"}},
		Codes: []MarkingCodeRow{{Line: 4, Error: "не маркированный товар"}}})
	rec := httptest.NewRecorder()
	Handler(board, Actions{}).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	body := rec.Body.String()
	for _, want := range []string{"«Основной» 156810", "«Реутов» 863112", "5000001288", "нет подходящего кода", "не маркированный товар"} {
		if !strings.Contains(body, want) {
			t.Errorf("page has no %q (status %d)", want, rec.Code)
		}
	}
}
