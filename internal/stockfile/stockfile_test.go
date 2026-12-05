package stockfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The real export attached to the assignment.
func TestParseRealExport(t *testing.T) {
	f, err := Read("testdata/stocks.csv", 0, Policy{})
	if err != nil {
		t.Fatal(err)
	}
	if f.DataRows != 3038 {
		t.Errorf("DataRows = %d, want 3038", f.DataRows)
	}
	if len(f.Entries) != 3035 {
		t.Errorf("unique barcodes = %d, want 3035", len(f.Entries))
	}

	cases := []struct {
		barcode string
		amount  int
		valid   bool
		code    string
		sev     Severity
	}{
		{"2091758726180", 12, true, "fraction", SevWarning},            // 12,5
		{"2072165510234", 0, false, "empty", SevError},                 // empty
		{"2084583409137", 0, true, "negative", SevWarning},             // -1
		{"2023383059630", 0, true, "negative", SevWarning},             // -3
		{"2005306713454", 0, false, "not_number", SevError},            // н/д
		{"2079810226823", 243, true, "duplicate_conflict", SevWarning}, // 283 and 243 -> min
		{"2039237906067", 7, true, "duplicate", SevInfo},               // 7 and 7
		{"2046243045086", 149, true, "duplicate", SevInfo},             // 149 and 149
	}
	for _, c := range cases {
		e := f.Entries[c.barcode]
		if e == nil {
			t.Errorf("%s: no entry", c.barcode)
			continue
		}
		if e.Valid != c.valid || (c.valid && e.Amount != c.amount) {
			t.Errorf("%s: got amount=%d valid=%v, want %d %v", c.barcode, e.Amount, e.Valid, c.amount, c.valid)
		}
		if !hasIssue(f, c.barcode, c.code, c.sev) {
			t.Errorf("%s: no issue %s/%s", c.barcode, c.code, c.sev)
		}
	}
	if e := f.Entries["2009845698470"]; e == nil || e.Amount != 0 || !e.Valid {
		t.Errorf("first row: %+v", e)
	}
	if e := f.Entries["2011678510539"]; e == nil || e.Amount != 106 {
		t.Errorf("last row: %+v", e)
	}
}

func TestParseVariants(t *testing.T) {
	data := "\xef\xbb\xbfBarcode\tAmount\r\n" +
		" 4600000000001 \t 5 \r\n" +
		"\r\n" +
		"4600000000002\t1 200\r\n" + // thousands separator
		"4,6E+12\t3\r\n" + // spoiled by Excel
		"4600000000003\t2.0\r\n"
	f, err := Parse([]byte(data), Policy{})
	if err != nil {
		t.Fatal(err)
	}
	if f.Entries["4600000000001"].Amount != 5 || f.Entries["4600000000002"].Amount != 1200 || f.Entries["4600000000003"].Amount != 2 {
		t.Errorf("entries: %+v %+v %+v", f.Entries["4600000000001"], f.Entries["4600000000002"], f.Entries["4600000000003"])
	}
	if f.DataRows != 4 {
		t.Errorf("DataRows = %d", f.DataRows)
	}
	if !hasIssue(f, "4,6E+12", "barcode", SevError) {
		t.Errorf("Excel-spoiled barcode not reported: %+v", f.Issues)
	}
}

func TestPolicies(t *testing.T) {
	data := "1;-1\n2;2,5\n3;4\n3;6\n"
	f, err := Parse([]byte(data), Policy{Negative: "skip", Fraction: "skip", Duplicate: "sum"})
	if err != nil {
		t.Fatal(err)
	}
	if f.Entries["1"].Valid || f.Entries["2"].Valid {
		t.Error("skip policies must invalidate the values")
	}
	if e := f.Entries["3"]; !e.Valid || e.Amount != 10 {
		t.Errorf("sum: %+v", e)
	}
	if err := (Policy{Duplicate: "avg"}).Validate(); err == nil {
		t.Error("unknown policy accepted")
	}
}

func TestFileLevelErrors(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tests := []struct {
		name string
		path string
		want error
	}{
		{"missing", filepath.Join(dir, "nope.csv"), ErrMissing},
		{"zero bytes", write("zero.csv", ""), ErrEmpty},
		{"blank lines", write("blank.csv", "\r\n\r\n"), ErrEmpty},
		{"header only", write("header.csv", "баркод;остаток\r\n"), ErrEmpty},
		{"nothing valid", write("garbage.csv", "баркод;остаток\n1;н/д\n2;\n"), ErrBroken},
		{"directory", dir, ErrBroken},
	}
	for _, tt := range tests {
		_, err := Read(tt.path, 0, Policy{})
		if !errors.Is(err, tt.want) {
			t.Errorf("%s: err = %v, want %v", tt.name, err, tt.want)
		}
	}
}

func hasIssue(f *File, barcode, code string, sev Severity) bool {
	for _, i := range f.Issues {
		if i.Barcode == barcode && i.Code == code && i.Severity == sev {
			return true
		}
	}
	return false
}

func TestWarehouseColumn(t *testing.T) {
	data := "баркод;склад;остаток\r\n" +
		"2000000000011;Основной;5\r\n" +
		"2000000000011;Реутов;7\r\n" + // same barcode on another warehouse: not a duplicate
		"2000000000028;Основной;3\r\n" +
		"2000000000028;Основной;4\r\n" + // duplicate within one warehouse
		"2000000000035;Реутов;н/д\r\n" +
		"2000000000042;;1\r\n" // no warehouse
	f, err := Parse([]byte(data), Policy{})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.WarehouseNames(); len(got) != 2 || got[0] != "Основной" || got[1] != "Реутов" {
		t.Fatalf("warehouses = %v", got)
	}
	main, reu := f.Part("Основной"), f.Part("Реутов")
	if main.DataRows != 3 || reu.DataRows != 2 || f.DataRows != 6 {
		t.Errorf("rows: main %d, reutov %d, all %d", main.DataRows, reu.DataRows, f.DataRows)
	}
	if e := main.Entries["2000000000011"]; e == nil || e.Amount != 5 {
		t.Errorf("main 011 = %+v", e)
	}
	if e := reu.Entries["2000000000011"]; e == nil || e.Amount != 7 {
		t.Errorf("reutov 011 = %+v", e)
	}
	if e := main.Entries["2000000000028"]; e == nil || e.Amount != 3 {
		t.Errorf("main 028 = %+v (want min of duplicates)", e)
	}
	if e := reu.Entries["2000000000035"]; e == nil || e.Valid {
		t.Errorf("reutov н/д must be invalid: %+v", e)
	}
	if len(main.Issues) != 1 || main.Issues[0].Code != "duplicate_conflict" {
		t.Errorf("main issues = %+v", main.Issues)
	}
	if len(f.Issues) != 1 || f.Issues[0].Code != "warehouse" {
		t.Errorf("file issues = %+v", f.Issues)
	}
	if len(f.Entries) != 0 {
		t.Errorf("whole-file entries must be empty with a warehouse column")
	}
}

func TestRealExportWithWarehouses(t *testing.T) {
	f, err := Read("../../exchange/stocks.csv", 0, Policy{})
	if err != nil {
		t.Skip("no real export:", err)
	}
	if f.Warehouses == nil {
		t.Skip("old format export")
	}
	if n := f.Part("Основной").DataRows; n != 3037 {
		t.Errorf("Основной rows = %d, want 3037", n)
	}
	if n := f.Part("Реутов").DataRows; n != 602 {
		t.Errorf("Реутов rows = %d, want 602", n)
	}
	if e := f.Part("Реутов").Entries["2099808452447"]; e == nil || e.Valid {
		t.Errorf("Реутов 2099808452447 must be invalid (н/д): %+v", e)
	}
}
