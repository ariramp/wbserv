// Package stockfile reads the warehouse export stocks.csv: barcode and
// amount, optionally with a warehouse column (barcode;warehouse;amount).
// With a warehouse column every warehouse is a separate part: duplicates and
// all other rules apply within one warehouse.
//
// A single bad row never fails the whole file: every row-level problem
// becomes an Issue and the barcode is either corrected (negative -> 0,
// fraction -> floor) or marked invalid, so it is not updated on WB.
// Problems with the file as a whole (missing, empty, still being written,
// unreadable) are returned as errors: in that case the caller must not
// touch WB at all.
package stockfile

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Errors for the file as a whole. Wrapped with details, check with errors.Is.
var (
	ErrMissing  = errors.New("файла нет")
	ErrEmpty    = errors.New("файл пустой")
	ErrUnstable = errors.New("файл ещё записывается")
	ErrBroken   = errors.New("файл не читается")
)

// Severity of a row-level problem.
type Severity string

const (
	SevError   Severity = "error"   // the value is unusable, the barcode is not updated
	SevWarning Severity = "warning" // the value was corrected and will be sent
	SevInfo    Severity = "info"    // nothing wrong with the result, just worth knowing
)

// Issue is a problem with one row (or one barcode across rows).
type Issue struct {
	Line     int      `json:"line"`
	Barcode  string   `json:"barcode"`
	Raw      string   `json:"raw"`
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
}

// Entry is the resolved amount for one barcode.
type Entry struct {
	Barcode string
	Amount  int
	Raw     string // value(s) as written in the file, for display
	Lines   []int
	Valid   bool // false: the value is unusable and the barcode must not be updated
}

// File is a parsed export.
type File struct {
	Path     string
	Size     int64
	ModTime  time.Time
	DataRows int
	Entries  map[string]*Entry
	Issues   []Issue

	// Warehouses is set when the file has a warehouse column: name as written
	// in the file -> its part. Then Entries of the whole file are empty and
	// Issues hold only problems that belong to no warehouse.
	Warehouses map[string]*File

	rows  map[string][]row
	order []string
}

// Part returns the part of one warehouse with the file's path and times.
func (f *File) Part(name string) *File {
	p := f.Warehouses[name]
	if p == nil {
		return nil
	}
	p.Path, p.Size, p.ModTime = f.Path, f.Size, f.ModTime
	return p
}

// WarehouseNames lists warehouse names found in the file, sorted.
func (f *File) WarehouseNames() []string {
	out := make([]string, 0, len(f.Warehouses))
	for n := range f.Warehouses {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Policy says what to do with suspicious values.
type Policy struct {
	Negative  string // "zero" (default) | "skip"
	Fraction  string // "floor" (default) | "skip"
	Duplicate string // conflicting duplicates: "min" (default) | "max" | "sum" | "skip"
}

func (p Policy) withDefaults() Policy {
	if p.Negative == "" {
		p.Negative = "zero"
	}
	if p.Fraction == "" {
		p.Fraction = "floor"
	}
	if p.Duplicate == "" {
		p.Duplicate = "min"
	}
	return p
}

// Validate reports unknown policy values.
func (p Policy) Validate() error {
	p = p.withDefaults()
	check := func(name, v string, allowed ...string) error {
		for _, a := range allowed {
			if v == a {
				return nil
			}
		}
		return fmt.Errorf("%s=%q: допустимо %s", name, v, strings.Join(allowed, ", "))
	}
	return errors.Join(
		check("NEGATIVE_POLICY", p.Negative, "zero", "skip"),
		check("FRACTION_POLICY", p.Fraction, "floor", "skip"),
		check("DUPLICATE_POLICY", p.Duplicate, "min", "max", "sum", "skip"),
	)
}

// MaxAmount is a sanity bound, not a WB limit: a bigger number is almost
// certainly a broken export (e.g. a barcode in the amount column).
const MaxAmount = 1_000_000

// Read reads and parses the file. To avoid reading a file that the warehouse
// program is writing right now, it waits until the file is at least `settle`
// old and checks that size and mtime did not change while reading.
func Read(path string, settle time.Duration, p Policy) (*File, error) {
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 && settle > 0 {
			time.Sleep(settle)
		}
		st, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrMissing, path)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBroken, err)
		}
		if st.IsDir() {
			return nil, fmt.Errorf("%w: %s — это папка, а не файл", ErrBroken, path)
		}
		if st.Size() == 0 {
			return nil, fmt.Errorf("%w: %s (0 байт)", ErrEmpty, path)
		}
		if settle > 0 && time.Since(st.ModTime()) < settle {
			continue // modified a moment ago, may still be written
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrMissing, path)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBroken, err)
		}
		st2, err := os.Stat(path)
		if err != nil || st2.Size() != st.Size() || !st2.ModTime().Equal(st.ModTime()) || int64(len(data)) != st.Size() {
			continue // changed while we were reading
		}
		f, err := Parse(data, p)
		if err != nil {
			return nil, err
		}
		f.Path, f.Size, f.ModTime = path, st.Size(), st.ModTime()
		return f, nil
	}
	return nil, fmt.Errorf("%w: %s менялся во время чтения", ErrUnstable, path)
}

var (
	reDigits  = regexp.MustCompile(`^\d+$`)
	reNumber  = regexp.MustCompile(`^[+-]?\d+(\.\d+)?$`)
	reSciNote = regexp.MustCompile(`^\d+([.,]\d+)?[eE][+-]?\d+$`)
	spaceLike = strings.NewReplacer(" ", "", " ", "", " ", "", "\t", "")
)

type row struct {
	line   int
	raw    string
	amount int
	ok     bool
}

// Parse parses the file content.
func Parse(data []byte, p Policy) (*File, error) {
	p = p.withDefaults()
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%w: в файле только пробелы и переводы строк", ErrEmpty)
	}

	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = detectComma(data)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	r.TrimLeadingSpace = true

	f := &File{Entries: map[string]*Entry{}, rows: map[string][]row{}}
	bcCol, amCol, whCol := 0, 1, -1
	first := true
	part := func(wh string) *File {
		if whCol < 0 {
			return f
		}
		p := f.Warehouses[wh]
		if p == nil {
			p = &File{Entries: map[string]*Entry{}, rows: map[string][]row{}}
			f.Warehouses[wh] = p
		}
		return p
	}

	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			var pe *csv.ParseError
			line := 0
			if errors.As(err, &pe) {
				line = pe.Line
			}
			f.add(Issue{Line: line, Code: "csv", Severity: SevError, Message: "строку не удалось разобрать: " + err.Error()})
			if pe == nil {
				return nil, fmt.Errorf("%w: %v", ErrBroken, err)
			}
			continue
		}
		line, _ := r.FieldPos(0)
		if allBlank(rec) {
			continue
		}
		if first {
			first = false
			if isHeader(rec) {
				bcCol, amCol, whCol = headerColumns(rec)
				if whCol >= 0 {
					f.Warehouses = map[string]*File{}
				}
				continue
			}
		}
		f.DataRows++

		if len(rec) <= bcCol || len(rec) <= amCol || len(rec) <= whCol {
			f.add(Issue{Line: line, Raw: strings.Join(rec, string(r.Comma)), Code: "columns", Severity: SevError,
				Message: "в строке не хватает колонок"})
			continue
		}
		bc := cleanCell(rec[bcCol])
		raw := strings.TrimSpace(rec[amCol])
		wh := ""
		if whCol >= 0 {
			if wh = cleanCell(rec[whCol]); wh == "" {
				f.add(Issue{Line: line, Barcode: bc, Raw: raw, Code: "warehouse", Severity: SevError,
					Message: "не указан склад — строку не используем"})
				continue
			}
		}
		pf := part(wh)
		if pf != f {
			pf.DataRows++
		}
		if msg := badBarcode(bc); msg != "" {
			pf.add(Issue{Line: line, Barcode: bc, Raw: raw, Code: "barcode", Severity: SevError, Message: msg})
			continue
		}
		amount, iss, ok := parseAmount(raw, p)
		if iss != nil {
			iss.Line, iss.Barcode, iss.Raw = line, bc, raw
			pf.add(*iss)
		}
		if _, seen := pf.rows[bc]; !seen {
			pf.order = append(pf.order, bc)
		}
		pf.rows[bc] = append(pf.rows[bc], row{line: line, raw: raw, amount: amount, ok: ok})
	}

	if f.DataRows == 0 {
		return nil, fmt.Errorf("%w: в файле нет строк с данными (только заголовок)", ErrEmpty)
	}

	parts := []*File{f}
	for _, n := range f.WarehouseNames() {
		parts = append(parts, f.Warehouses[n])
	}
	valid := 0
	for _, pf := range parts {
		for _, bc := range pf.order {
			e := resolve(bc, pf.rows[bc], p, pf)
			pf.Entries[bc] = e
			if e.Valid {
				valid++
			}
		}
		pf.rows, pf.order = nil, nil
		sort.SliceStable(pf.Issues, func(i, j int) bool { return pf.Issues[i].Line < pf.Issues[j].Line })
	}
	if valid == 0 {
		return nil, fmt.Errorf("%w: в файле %d строк, но ни одной корректной", ErrBroken, f.DataRows)
	}
	return f, nil
}

func (f *File) add(i Issue) { f.Issues = append(f.Issues, i) }

// resolve turns all rows of one barcode into a single Entry.
func resolve(bc string, rs []row, p Policy, f *File) *Entry {
	e := &Entry{Barcode: bc, Valid: true}
	raws := make([]string, 0, len(rs))
	for _, r := range rs {
		e.Lines = append(e.Lines, r.line)
		raws = append(raws, r.raw)
		if !r.ok {
			e.Valid = false
		}
	}
	e.Raw = strings.Join(raws, " / ")
	if len(rs) == 1 {
		e.Amount = rs[0].amount
		return e
	}

	lines := joinInts(e.Lines)
	if !e.Valid {
		f.add(Issue{Line: rs[0].line, Barcode: bc, Raw: e.Raw, Code: "duplicate_invalid", Severity: SevError,
			Message: fmt.Sprintf("баркод встречается в строках %s, и одно из значений некорректно — остаток не обновляем", lines)})
		return e
	}
	same := true
	for _, r := range rs[1:] {
		if r.amount != rs[0].amount {
			same = false
		}
	}
	if same {
		e.Amount = rs[0].amount
		f.add(Issue{Line: rs[0].line, Barcode: bc, Raw: e.Raw, Code: "duplicate", Severity: SevInfo,
			Message: fmt.Sprintf("баркод повторяется в строках %s с одинаковым значением", lines)})
		return e
	}

	amounts := make([]int, len(rs))
	for i, r := range rs {
		amounts[i] = r.amount
	}
	amount, ok := Combine(p.Duplicate, amounts)
	if !ok {
		e.Valid = false
		f.add(Issue{Line: rs[0].line, Barcode: bc, Raw: e.Raw, Code: "duplicate_conflict", Severity: SevError,
			Message: fmt.Sprintf("баркод в строках %s с разными значениями (%s) — остаток не обновляем (DUPLICATE_POLICY=skip)", lines, e.Raw)})
		return e
	}
	e.Amount = amount
	f.add(Issue{Line: rs[0].line, Barcode: bc, Raw: e.Raw, Code: "duplicate_conflict", Severity: SevWarning,
		Message: fmt.Sprintf("баркод в строках %s с разными значениями (%s) — взяли %d (DUPLICATE_POLICY=%s)", lines, e.Raw, amount, p.Duplicate)})
	return e
}

// Combine merges several amounts by rule: min, max, sum; "skip" (or unknown) -> not ok.
func Combine(rule string, amounts []int) (int, bool) {
	if len(amounts) == 0 {
		return 0, false
	}
	res := amounts[0]
	for _, a := range amounts[1:] {
		switch rule {
		case "min":
			res = min(res, a)
		case "max":
			res = max(res, a)
		case "sum":
			res += a
		default:
			return 0, false
		}
	}
	return res, true
}

// parseAmount returns the amount to send, an optional issue and whether the value is usable.
func parseAmount(raw string, p Policy) (int, *Issue, bool) {
	s := spaceLike.Replace(strings.Trim(strings.TrimSpace(raw), `"'`))
	if s == "" {
		return 0, &Issue{Code: "empty", Severity: SevError, Message: "пустой остаток — не обновляем"}, false
	}
	s = strings.Replace(s, ",", ".", 1)
	if !reNumber.MatchString(s) {
		return 0, &Issue{Code: "not_number", Severity: SevError, Message: fmt.Sprintf("остаток «%s» — не число, не обновляем", raw)}, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, &Issue{Code: "not_number", Severity: SevError, Message: fmt.Sprintf("остаток «%s» — не число, не обновляем", raw)}, false
	}
	if v < 0 {
		if p.Negative == "zero" {
			return 0, &Issue{Code: "negative", Severity: SevWarning, Message: fmt.Sprintf("отрицательный остаток %s — отправляем 0", raw)}, true
		}
		return 0, &Issue{Code: "negative", Severity: SevError, Message: fmt.Sprintf("отрицательный остаток %s — не обновляем (NEGATIVE_POLICY=skip)", raw)}, false
	}
	if v > MaxAmount {
		return 0, &Issue{Code: "too_big", Severity: SevError, Message: fmt.Sprintf("остаток %s подозрительно большой — не обновляем", raw)}, false
	}
	if v != math.Trunc(v) {
		if p.Fraction == "floor" {
			n := int(math.Floor(v))
			return n, &Issue{Code: "fraction", Severity: SevWarning, Message: fmt.Sprintf("дробный остаток %s — округлили вниз до %d", raw, n)}, true
		}
		return 0, &Issue{Code: "fraction", Severity: SevError, Message: fmt.Sprintf("дробный остаток %s — не обновляем (FRACTION_POLICY=skip)", raw)}, false
	}
	return int(v), nil, true
}

func badBarcode(bc string) string {
	switch {
	case bc == "":
		return "пустой баркод"
	case reSciNote.MatchString(bc):
		return fmt.Sprintf("баркод «%s» в экспоненциальной записи — похоже, файл испорчен Excel", bc)
	case strings.ContainsAny(bc, " \t "):
		return fmt.Sprintf("в баркоде «%s» есть пробелы", bc)
	case len(bc) > 64:
		return "баркод длиннее 64 символов"
	}
	return ""
}

// detectComma looks at the first line: ';' and tab win over ','
// because ',' is also used as a decimal separator.
func detectComma(data []byte) rune {
	line := data
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		line = data[:i]
	}
	switch {
	case bytes.Contains(line, []byte(";")):
		return ';'
	case bytes.Contains(line, []byte("\t")):
		return '\t'
	case bytes.Contains(line, []byte(",")):
		return ','
	}
	return ';'
}

func isHeader(rec []string) bool {
	first := cleanCell(rec[0])
	return first != "" && !reDigits.MatchString(first) && !reSciNote.MatchString(first)
}

// headerColumns finds the barcode, amount and (optional, -1) warehouse columns.
func headerColumns(rec []string) (bc, am, wh int) {
	bc, am, wh = -1, -1, -1
	for i, h := range rec {
		h = strings.ToLower(cleanCell(h))
		switch {
		case bc < 0 && containsAny(h, "баркод", "barcode", "штрихкод", "штрих-код", "шк", "sku", "ean"):
			bc = i
		case am < 0 && containsAny(h, "остат", "amount", "stock", "qty", "кол"):
			am = i
		case wh < 0 && containsAny(h, "склад", "warehouse"):
			wh = i
		}
	}
	if bc < 0 || am < 0 || bc == am {
		return 0, 1, -1
	}
	return bc, am, wh
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

func cleanCell(s string) string { return strings.TrimSpace(strings.Trim(strings.TrimSpace(s), `"'`)) }

func allBlank(rec []string) bool {
	for _, c := range rec {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

func joinInts(xs []int) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, ", ")
}
