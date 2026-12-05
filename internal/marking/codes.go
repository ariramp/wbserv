// Package marking attaches Честный знак marking codes to FBS orders of
// marked goods: it puts such orders into one supply per warehouse and
// attaches a code with the same barcode (GTIN) to every order.
//
// Allowed changes on WB: create a supply (once per warehouse), add marked
// orders to it, attach codes. Supplies are never closed or handed over and
// other orders are never touched.
package marking

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// GS is the group separator inside a DataMatrix code. It is part of the code.
const GS = "\x1d"

// Code is one marking code from the file.
type Code struct {
	Line    int
	Value   string // exactly as in the file, GS included
	GTIN    string // 14 digits
	Barcode string // GTIN without leading zeros = barcode of the size
	Err     string // why the code is unusable
}

// Key identifies a code regardless of the crypto tail: 01+GTIN+21+serial.
func Key(v string) string {
	if i := strings.Index(v, GS); i >= 0 {
		return v[:i]
	}
	return v
}

// Display shows the code with a visible GS.
func Display(v string) string { return strings.ReplaceAll(v, GS, "<GS>") }

// LoadCodes reads one code per line. Only line ends (\n, \r\n) are removed:
// GS and every other character is part of the code.
func LoadCodes(path string) ([]Code, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("файла кодов маркировки нет: %s", path)
	}
	if err != nil {
		return nil, fmt.Errorf("файл кодов маркировки не читается: %w", err)
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var out []Code
	seen := map[string]int{}
	for i, l := range bytes.Split(data, []byte("\n")) {
		l = bytes.TrimSuffix(l, []byte("\r"))
		if len(bytes.TrimSpace(l)) == 0 {
			continue
		}
		c := parseCode(i+1, string(l))
		if c.Err == "" {
			if prev, dup := seen[Key(c.Value)]; dup {
				c.Err = fmt.Sprintf("тот же код уже есть в строке %d — каждый код используется один раз", prev)
			} else {
				seen[Key(c.Value)] = c.Line
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func parseCode(line int, v string) Code {
	c := Code{Line: line, Value: v}
	if len(v) < 19 || v[:2] != "01" || v[16:18] != "21" || !digits(v[2:16]) {
		c.Err = "не похоже на код маркировки (ожидается 01 + GTIN из 14 цифр + 21 + серийный номер)"
		return c
	}
	c.GTIN = v[2:16]
	c.Barcode = strings.TrimLeft(c.GTIN, "0")
	if !strings.Contains(v, GS) {
		c.Err = "в коде нет символа GS (0x1D) — код обрезан, WB его не примет"
	}
	return c
}

func digits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
