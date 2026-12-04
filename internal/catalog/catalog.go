// Package catalog maps barcodes from the warehouse export to WB size IDs
// (chrtID). WB stopped accepting barcodes in the stocks methods, so every
// update needs this map. It is built from the Content API (read only).
package catalog

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/ariramp/wbserv/internal/wb"
)

// Item is one size on WB.
type Item struct {
	ChrtID     int64    `json:"chrtId"`
	NmID       int64    `json:"nmId"`
	VendorCode string   `json:"vendorCode"`
	TechSize   string   `json:"techSize"`
	Title      string   `json:"title"`
	Barcodes   []string `json:"barcodes"`
}

// Catalog is the barcode <-> size map.
type Catalog struct {
	ByChrt    map[int64]*Item
	ByBarcode map[string]*Item
	// Ambiguous barcodes belong to several sizes; they are never synced.
	Ambiguous map[string][]int64
	Cards     int
	LoadedAt  time.Time
}

// Pager loads one page of cards.
type Pager interface {
	CardsPage(ctx context.Context, cur wb.Cursor, limit int) (*wb.CardsPage, error)
}

// PageSize is the maximum page size of the cards list.
const PageSize = 100

// Load reads all cards page by page.
func Load(ctx context.Context, p Pager) (*Catalog, error) {
	c := &Catalog{ByChrt: map[int64]*Item{}, ByBarcode: map[string]*Item{}, Ambiguous: map[string][]int64{}}
	seenCards := map[int64]bool{}
	seenCursor := map[string]bool{}
	cur := wb.Cursor{}
	for page := 1; ; page++ {
		res, err := p.CardsPage(ctx, cur, PageSize)
		if err != nil {
			return nil, fmt.Errorf("каталог WB, страница %d: %w", page, err)
		}
		for _, card := range res.Cards {
			if seenCards[card.NmID] {
				continue
			}
			seenCards[card.NmID] = true
			c.Cards++
			c.add(card)
		}
		if len(res.Cards) == 0 || res.Cursor.Total < PageSize {
			break
		}
		next := wb.Cursor{UpdatedAt: res.Cursor.UpdatedAt, NmID: res.Cursor.NmID}
		key := fmt.Sprint(next.UpdatedAt, "/", next.NmID)
		if next.UpdatedAt == "" || seenCursor[key] {
			return nil, errors.New("каталог WB: курсор не двигается, загрузка остановлена")
		}
		seenCursor[key] = true
		cur = next
	}
	c.LoadedAt = time.Now()
	return c, nil
}

func (c *Catalog) add(card wb.Card) {
	for _, sz := range card.Sizes {
		if sz.ChrtID == 0 || c.ByChrt[sz.ChrtID] != nil {
			continue
		}
		it := &Item{ChrtID: sz.ChrtID, NmID: card.NmID, VendorCode: card.VendorCode,
			TechSize: sz.TechSize, Title: card.Title}
		c.ByChrt[sz.ChrtID] = it
		for _, b := range sz.Skus {
			if b == "" {
				continue
			}
			it.Barcodes = append(it.Barcodes, b)
			if ids, amb := c.Ambiguous[b]; amb {
				c.Ambiguous[b] = append(ids, sz.ChrtID)
				continue
			}
			if other := c.ByBarcode[b]; other != nil && other.ChrtID != sz.ChrtID {
				c.Ambiguous[b] = []int64{other.ChrtID, sz.ChrtID}
				delete(c.ByBarcode, b)
				continue
			}
			c.ByBarcode[b] = it
		}
	}
}

// ChrtIDs returns all sizes, sorted.
func (c *Catalog) ChrtIDs() []int64 {
	ids := make([]int64, 0, len(c.ByChrt))
	for id := range c.ByChrt {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}
