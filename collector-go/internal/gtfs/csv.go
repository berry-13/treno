// Package gtfs ports packages/gtfs: CSV parsing, the Trenord GTFS loader,
// schedule queries and the ATM static-feed loader.
package gtfs

import "strings"

// ParseCsv is csv.ts parseCsv: quoted fields with "" escapes and embedded
// separators/newlines, \r ignored, BOM stripped, trailing empty rows dropped.
func ParseCsv(text string) (header []string, rows [][]string) {
	text = strings.TrimPrefix(text, "\uFEFF")
	var row []string
	var field strings.Builder
	inQuotes := false
	n := len(text)
	for i := 0; i < n; i++ {
		c := text[i]
		if inQuotes {
			if c == '"' {
				if i+1 < n && text[i+1] == '"' {
					field.WriteByte('"')
					i++
				} else {
					inQuotes = false
				}
			} else {
				field.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"':
			inQuotes = true
		case ',':
			row = append(row, field.String())
			field.Reset()
		case '\r':
		case '\n':
			row = append(row, field.String())
			field.Reset()
			rows = append(rows, row)
			row = nil
		default:
			field.WriteByte(c)
		}
	}
	if field.Len() > 0 || len(row) > 0 {
		row = append(row, field.String())
		rows = append(rows, row)
	}
	for len(rows) > 0 {
		last := rows[len(rows)-1]
		if len(last) == 1 && last[0] == "" {
			rows = rows[:len(rows)-1]
		} else {
			break
		}
	}
	if len(rows) > 0 {
		header = rows[0]
		rows = rows[1:]
	}
	return header, rows
}

// Table is csv.ts table(): header index lookup, -1 when absent.
type Table struct {
	Header []string
	Rows   [][]string
	idx    map[string]int
}

func NewTable(text string) *Table {
	h, r := ParseCsv(text)
	t := &Table{Header: h, Rows: r, idx: map[string]int{}}
	for i, c := range h {
		t.idx[c] = i // later duplicates win, like Map.set
	}
	return t
}

func (t *Table) IndexOf(col string) int {
	if v, ok := t.idx[col]; ok {
		return v
	}
	return -1
}

// cell is r[i] ?? undefined: ok=false when the index is absent or out of range.
func cell(r []string, i int) (string, bool) {
	if i < 0 || i >= len(r) {
		return "", false
	}
	return r[i], true
}
