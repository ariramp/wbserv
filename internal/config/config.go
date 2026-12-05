// Package config reads settings from environment variables (and an optional
// .env file). API addresses and the token are always settings, never code.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ariramp/wbserv/internal/stockfile"
)

// Config is the whole service configuration.
type Config struct {
	Token          string
	ContentURL     string
	MarketplaceURL string
	CommonURL      string
	WarehouseID    int64
	// Warehouses: name in the stocks file -> WB warehouse id (WB_WAREHOUSES).
	// Without WB_WAREHOUSES it is one warehouse WB_WAREHOUSE_ID with an empty name.
	Warehouses []Warehouse

	OrdersLookback    time.Duration
	MarkedVendorCodes []string
	MarkingCodesFile  string
	SupplyName        string
	StateFile         string

	StocksFile string
	Interval   time.Duration
	HTTPAddr   string
	LogDir     string
	LogLevel   string
	LogMaxMB   int
	LogKeep    int

	MinRequestInterval time.Duration
	MaxRetries         int
	PassTimeout        time.Duration
	BatchSize          int
	BisectBudget       int
	Verify             bool
	DryRun             bool

	CatalogRefresh    time.Duration
	ReconcileInterval time.Duration
	FileSettle        time.Duration
	StaleAfter        time.Duration
	MinRowsShare      float64

	GuardMaxChangeShare float64
	GuardMaxZeroShare   float64
	GuardMinItems       int

	FilePolicy   stockfile.Policy
	MultiBarcode string

	TelegramToken  string
	TelegramChatID string
}

// Warehouse is one managed WB warehouse.
type Warehouse struct {
	Name string // as written in the stocks file; "" for the old two-column format
	ID   int64
}

// WarehouseIDs returns ids of all managed warehouses.
func (c *Config) WarehouseIDs() []int64 {
	out := make([]int64, len(c.Warehouses))
	for i, w := range c.Warehouses {
		out[i] = w.ID
	}
	return out
}

func parseWarehouses(v string) ([]Warehouse, error) {
	var out []Warehouse
	seenName, seenID := map[string]bool{}, map[int64]bool{}
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.LastIndex(part, ":")
		if i <= 0 {
			return nil, fmt.Errorf("WB_WAREHOUSES: «%s» — ожидается Имя:id, например Основной:156810", part)
		}
		name := strings.TrimSpace(part[:i])
		id, err := strconv.ParseInt(strings.TrimSpace(part[i+1:]), 10, 64)
		if err != nil || id <= 0 || name == "" {
			return nil, fmt.Errorf("WB_WAREHOUSES: «%s» — ожидается Имя:id, например Основной:156810", part)
		}
		if seenName[name] || seenID[id] {
			return nil, fmt.Errorf("WB_WAREHOUSES: склад «%s» (%d) указан дважды", name, id)
		}
		seenName[name], seenID[id] = true, true
		out = append(out, Warehouse{Name: name, ID: id})
	}
	return out, nil
}

// Load reads the environment and validates it.
func Load() (*Config, error) {
	p := &parser{}
	c := &Config{
		Token:          p.str("WB_TOKEN", ""),
		ContentURL:     p.str("WB_CONTENT_URL", ""),
		MarketplaceURL: p.str("WB_MARKETPLACE_URL", ""),
		CommonURL:      p.str("WB_COMMON_URL", ""),
		WarehouseID:    p.int64("WB_WAREHOUSE_ID", 0),

		StocksFile: p.str("STOCKS_FILE", "./exchange/stocks.csv"),
		Interval:   p.dur("SYNC_INTERVAL", time.Minute),
		HTTPAddr:   p.str("HTTP_ADDR", "127.0.0.1:8080"),
		LogDir:     p.str("LOG_DIR", "./logs"),
		LogLevel:   p.str("LOG_LEVEL", "info"),
		LogMaxMB:   p.int("LOG_MAX_MB", 50),
		LogKeep:    p.int("LOG_KEEP", 10),

		MinRequestInterval: p.dur("WB_MIN_INTERVAL", 1500*time.Millisecond),
		MaxRetries:         p.int("WB_MAX_RETRIES", 5),
		PassTimeout:        p.dur("PASS_TIMEOUT", 5*time.Minute),
		BatchSize:          p.int("BATCH_SIZE", 1000),
		BisectBudget:       p.int("BISECT_BUDGET", 40),
		Verify:             p.bool("VERIFY_AFTER_UPDATE", true),
		DryRun:             p.bool("DRY_RUN", false),

		CatalogRefresh:    p.dur("CATALOG_REFRESH", 30*time.Minute),
		ReconcileInterval: p.dur("RECONCILE_INTERVAL", 0),
		FileSettle:        p.dur("FILE_SETTLE", 2*time.Second),
		StaleAfter:        p.dur("STALE_AFTER", 15*time.Minute),
		MinRowsShare:      p.float("MIN_ROWS_SHARE", 0.8),

		GuardMaxChangeShare: p.float("GUARD_MAX_CHANGE_SHARE", 0.5),
		GuardMaxZeroShare:   p.float("GUARD_MAX_ZERO_SHARE", 0.2),
		GuardMinItems:       p.int("GUARD_MIN_ITEMS", 20),

		FilePolicy: stockfile.Policy{
			Negative:  p.str("NEGATIVE_POLICY", "zero"),
			Fraction:  p.str("FRACTION_POLICY", "floor"),
			Duplicate: p.str("DUPLICATE_POLICY", "min"),
		},
		MultiBarcode: p.str("MULTI_BARCODE_POLICY", "sum"),

		TelegramToken:  p.str("TELEGRAM_BOT_TOKEN", ""),
		TelegramChatID: p.str("TELEGRAM_CHAT_ID", ""),

		OrdersLookback:   p.dur("ORDERS_LOOKBACK", 30*24*time.Hour),
		MarkingCodesFile: p.str("MARKING_CODES_FILE", "./exchange/marking_codes.txt"),
		SupplyName:       p.str("SUPPLY_NAME", "wbserv маркировка"),
		StateFile:        p.str("STATE_FILE", "./logs/state.json"),
	}
	for _, v := range strings.Split(p.str("MARKED_VENDOR_CODES", ""), ",") {
		if v = strings.TrimSpace(v); v != "" {
			c.MarkedVendorCodes = append(c.MarkedVendorCodes, v)
		}
	}

	errs := p.errs
	need := func(name, v string) {
		if strings.TrimSpace(v) == "" {
			errs = append(errs, fmt.Errorf("%s не задан", name))
		}
	}
	need("WB_TOKEN", c.Token)
	need("WB_CONTENT_URL", c.ContentURL)
	need("WB_MARKETPLACE_URL", c.MarketplaceURL)
	need("WB_COMMON_URL", c.CommonURL)
	if whs := p.str("WB_WAREHOUSES", ""); whs != "" {
		list, err := parseWarehouses(whs)
		if err != nil {
			errs = append(errs, err)
		}
		c.Warehouses = list
		if c.WarehouseID > 0 && len(list) > 0 {
			found := false
			for _, w := range list {
				found = found || w.ID == c.WarehouseID
			}
			if !found {
				errs = append(errs, fmt.Errorf("WB_WAREHOUSE_ID=%d нет в WB_WAREHOUSES — уберите WB_WAREHOUSE_ID или добавьте склад", c.WarehouseID))
			}
		}
	} else if c.WarehouseID > 0 {
		c.Warehouses = []Warehouse{{ID: c.WarehouseID}}
	}
	if len(c.Warehouses) == 0 {
		errs = append(errs, errors.New("склады не заданы: укажите WB_WAREHOUSES=Основной:156810,Реутов:863112 (имя как в колонке «склад» выгрузки) или WB_WAREHOUSE_ID"))
	}
	if c.Interval < 10*time.Second {
		errs = append(errs, errors.New("SYNC_INTERVAL меньше 10s — WB не позволит"))
	}
	if c.BatchSize < 1 || c.BatchSize > 1000 {
		errs = append(errs, errors.New("BATCH_SIZE должен быть от 1 до 1000"))
	}
	for name, v := range map[string]float64{"MIN_ROWS_SHARE": c.MinRowsShare,
		"GUARD_MAX_CHANGE_SHARE": c.GuardMaxChangeShare, "GUARD_MAX_ZERO_SHARE": c.GuardMaxZeroShare} {
		if v < 0 || v > 1 {
			errs = append(errs, fmt.Errorf("%s должен быть от 0 до 1", name))
		}
	}
	if err := c.FilePolicy.Validate(); err != nil {
		errs = append(errs, err)
	}
	switch c.MultiBarcode {
	case "sum", "min", "max", "skip":
	default:
		errs = append(errs, fmt.Errorf("MULTI_BARCODE_POLICY=%q: допустимо sum, min, max, skip", c.MultiBarcode))
	}
	if (c.TelegramToken == "") != (c.TelegramChatID == "") {
		errs = append(errs, errors.New("для Telegram нужны оба параметра: TELEGRAM_BOT_TOKEN и TELEGRAM_CHAT_ID"))
	}
	return c, errors.Join(errs...)
}

// LoadDotEnv sets variables from a .env file. Variables that are already set
// in the environment win. A missing file is not an error.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("%s:%d: ожидается KEY=VALUE", path, n)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return sc.Err()
}

type parser struct{ errs []error }

func (p *parser) str(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func (p *parser) int(k string, def int) int {
	v := p.str(k, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s=%q: ожидается целое число", k, v))
	}
	return n
}

func (p *parser) int64(k string, def int64) int64 {
	v := p.str(k, "")
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s=%q: ожидается целое число", k, v))
	}
	return n
}

func (p *parser) float(k string, def float64) float64 {
	v := p.str(k, "")
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(strings.Replace(v, ",", ".", 1), 64)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s=%q: ожидается число", k, v))
	}
	return f
}

func (p *parser) dur(k string, def time.Duration) time.Duration {
	v := p.str(k, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s=%q: ожидается длительность, например 1m или 1500ms", k, v))
	}
	return d
}

func (p *parser) bool(k string, def bool) bool {
	v := strings.ToLower(p.str(k, ""))
	switch v {
	case "":
		return def
	case "1", "true", "yes", "on", "да":
		return true
	case "0", "false", "no", "off", "нет":
		return false
	}
	p.errs = append(p.errs, fmt.Errorf("%s=%q: ожидается true или false", k, v))
	return def
}
