// Command fakewb runs an offline imitation of the WB API for a demo without
// the sandbox. The catalog is built from a stocks file: 5 barcodes per card,
// the first size of every 20th card gets a second barcode, the last 50
// barcodes of the file have no card.
// Two warehouses like in the sandbox: 156810 (ours) and 863112 (another project).
//
//	go run ./cmd/fakewb -csv internal/stockfile/testdata/stocks.csv
package main

import (
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ariramp/wbserv/internal/wb"
	"github.com/ariramp/wbserv/internal/wbfake"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9000", "адрес")
	csvPath := flag.String("csv", "internal/stockfile/testdata/stocks.csv", "файл, из которого строится каталог")
	token := flag.String("token", "fake-token", "ожидаемый токен")
	interval := flag.Duration("interval", time.Second, "минимальный интервал между запросами к marketplace API")
	flag.Parse()

	data, err := os.ReadFile(*csvPath)
	if err != nil {
		log.Fatal(err)
	}
	var barcodes []string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")[1:] {
		if bc, _, ok := strings.Cut(line, ";"); ok && bc != "" && !seen[bc] {
			seen[bc] = true
			barcodes = append(barcodes, bc)
		}
	}
	var cards []wb.Card
	chrt := int64(100000000)
	for i := 0; i+5 <= len(barcodes)-50; i += 5 {
		card := wb.Card{NmID: int64(500000 + i), VendorCode: fmt.Sprintf("TS-%04d", i/5+1),
			Title:     fmt.Sprintf("Футболка тестовая %04d", i/5+1),
			UpdatedAt: time.Date(2026, 12, 2, 0, 0, i, 0, time.UTC).Format(time.RFC3339Nano)}
		for j, sz := range []string{"S", "M", "L", "XL", "XXL"} {
			chrt++
			card.Sizes = append(card.Sizes, wb.Size{ChrtID: chrt, TechSize: sz, Skus: []string{barcodes[i+j]}})
		}
		cards = append(cards, card)
	}
	// The first size of every 20th card takes over the barcode of the next
	// card's first size: one size, two barcodes, like in the sandbox.
	for i := 20; i+1 < len(cards); i += 20 {
		cards[i].Sizes[0].Skus = append(cards[i].Sizes[0].Skus, cards[i+1].Sizes[0].Skus...)
		cards[i+1].Sizes = cards[i+1].Sizes[1:]
	}

	fake := wbfake.New(*token, cards, []wb.Warehouse{
		{Name: "Склад Реутов", OfficeID: 481, ID: 863112, CargoType: 1, DeliveryType: 1},
		{Name: "Основной склад", OfficeID: 930, ID: 156810, CargoType: 1, DeliveryType: 1},
	})
	fake.MinInterval = *interval
	for _, c := range cards {
		for _, s := range c.Sizes {
			fake.SetStock(156810, s.ChrtID, rand.IntN(250))
		}
	}
	log.Printf("fake WB: %d карточек, токен %q, http://%s", len(cards), *token, *addr)
	log.Fatal(http.ListenAndServe(*addr, fake))
}
