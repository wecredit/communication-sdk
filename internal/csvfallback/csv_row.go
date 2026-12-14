package csvfallback

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Row is one CSV audience line after header mapping.
type Row struct {
	LineNo            int64
	Process           string
	Phone             string
	Vendor            string
	TemplateName      string
	AppId             string
	VariablesValue    string
	Link              string
	Tag1              string
	Tag2              string
	DynamicMobile     string
	ScheduledAt       time.Time
	IsFollowUpMessage int
	Base              string
	BatchId           string
	UploadedBy        string
	SkipReason        string
}

var requiredHeaders = []string{"Process", "Phone"}

// StreamRows yields data rows from a CSV reader starting after afterLineNo.
// lineNo is 1-based among data rows (header is not counted).
func StreamRows(r io.Reader, afterLineNo int64, visit func(Row) error) error {
	cr := csv.NewReader(r)
	// Allow missing trailing optional columns; col() already treats absent fields as "".
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	cr.TrimLeadingSpace = true

	header, err := cr.Read()
	if err != nil {
		return fmt.Errorf("read csv header: %w", err)
	}
	idx, err := mapHeaders(header)
	if err != nil {
		return err
	}

	var lineNo int64
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read csv row: %w", err)
		}
		lineNo++
		if lineNo <= afterLineNo {
			continue
		}
		row := parseRow(lineNo, rec, idx)
		if err := visit(row); err != nil {
			return err
		}
	}
}

func mapHeaders(header []string) (map[string]int, error) {
	idx := make(map[string]int, len(header))
	for i, h := range header {
		name := strings.TrimSpace(h)
		// Excel often writes a UTF-8 BOM on the first header cell.
		name = strings.TrimPrefix(name, "\ufeff")
		if name == "" {
			continue
		}
		idx[strings.ToLower(name)] = i
	}
	for _, req := range requiredHeaders {
		if _, ok := idx[strings.ToLower(req)]; !ok {
			return nil, fmt.Errorf("csv missing required column %s", req)
		}
	}
	return idx, nil
}

func col(rec []string, idx map[string]int, name string) string {
	i, ok := idx[strings.ToLower(name)]
	if !ok || i < 0 || i >= len(rec) {
		return ""
	}
	return strings.TrimSpace(rec[i])
}

func parseRow(lineNo int64, rec []string, idx map[string]int) Row {
	row := Row{
		LineNo:         lineNo,
		Process:        col(rec, idx, "Process"),
		Phone:          normalizePhone(col(rec, idx, "Phone")),
		Vendor:         col(rec, idx, "Vendor"),
		TemplateName:   col(rec, idx, "TemplateName"),
		AppId:          col(rec, idx, "AppId"),
		VariablesValue: col(rec, idx, "VariablesValue"),
		Link:           col(rec, idx, "Link"),
		Tag1:           col(rec, idx, "Tag1"),
		Tag2:           col(rec, idx, "Tag2"),
		DynamicMobile:  col(rec, idx, "DynamicMobile"),
		Base:           col(rec, idx, "Base"),
		BatchId:        col(rec, idx, "BatchId"),
		UploadedBy:     col(rec, idx, "UploadedBy"),
	}
	if row.Process == "" {
		row.SkipReason = "blank process"
		return row
	}
	// Digits-only after normalizePhone; require Indian mobile length + leading 6–9.
	if len(row.Phone) != 10 || row.Phone[0] < '6' || row.Phone[0] > '9' {
		row.SkipReason = "invalid phone"
		return row
	}
	if v := col(rec, idx, "isFollowUpMessage"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			row.IsFollowUpMessage = n
		}
	}
	if v := col(rec, idx, "ScheduledAt"); v != "" {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", v, time.Local); err == nil {
			row.ScheduledAt = t
		} else if t, err := time.ParseInLocation("2006-01-02T15:04:05", v, time.Local); err == nil {
			row.ScheduledAt = t
		}
	}
	return row
}

func normalizePhone(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		// ASCII digits only — unicode.IsDigit + byte(r) corrupts non-ASCII numerals.
		if r >= '0' && r <= '9' {
			b.WriteByte(byte(r))
		}
	}
	digits := b.String()
	// Only strip a country code when the value is exactly 91 + 10-digit mobile.
	// Do not take the last 10 digits of arbitrary overlong "91…" strings.
	if len(digits) == 12 && strings.HasPrefix(digits, "91") {
		return digits[2:]
	}
	return digits
}
