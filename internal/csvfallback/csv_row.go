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
	TemplateReference string // SMS DLT / template ref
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

	// ZapCash collection fields (WhatsApp, RCS, PUSH, IVR lanes)
	Stage              float64
	ApplicationNumber  string
	CustomerName       string
	CampaignDate       string
	CollectionSlot     string
	EmiAmount          string
	DueDate            string
	PaymentLink        string
	TotalPayableAmount string
	TodayPayableAmount string
	SavingAmount       string
	BounceCharge       string
	ProcessName        string

	// ZapCash PUSH fields; DeviceTokens is pipe- or semicolon-separated.
	DeviceTokens      []string
	UserId            string
	NotificationEvent string
	DeepLink          string
	Description       string

	SkipReason string
}

// StreamRows yields data rows from a CSV reader starting after afterLineNo.
// lineNo is 1-based among data rows (header is not counted).
// schema defaults to SchemaMarketingWA when blank.
func StreamRows(r io.Reader, afterLineNo int64, visit func(Row) error) error {
	return StreamRowsForSchema(r, afterLineNo, SchemaMarketingWA, visit)
}

// StreamRowsForSchema is StreamRows with an explicit schema kind.
func StreamRowsForSchema(r io.Reader, afterLineNo int64, schema string, visit func(Row) error) error {
	cr := csv.NewReader(r)
	// Allow missing trailing optional columns; col() already treats absent fields as "".
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	cr.TrimLeadingSpace = true

	header, err := cr.Read()
	if err != nil {
		return fmt.Errorf("read csv header: %w", err)
	}
	idx, err := mapHeaders(header, schema)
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
		row := parseRow(lineNo, rec, idx, schema)
		if err := visit(row); err != nil {
			return err
		}
	}
}

func requiredHeadersForSchema(schema string) []string {
	switch strings.TrimSpace(schema) {
	case SchemaMarketingSMS:
		return []string{"Process", "Phone"}
	case SchemaZapCash:
		return []string{"Phone", "Stage"}
	default:
		return []string{"Process", "Phone"}
	}
}

func mapHeaders(header []string, schema string) (map[string]int, error) {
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
	for _, req := range requiredHeadersForSchema(schema) {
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

func parseRow(lineNo int64, rec []string, idx map[string]int, schema string) Row {
	row := Row{
		LineNo:             lineNo,
		Process:            col(rec, idx, "Process"),
		Phone:              normalizePhone(col(rec, idx, "Phone")),
		Vendor:             col(rec, idx, "Vendor"),
		TemplateName:       col(rec, idx, "TemplateName"),
		AppId:              col(rec, idx, "AppId"),
		TemplateReference:  firstNonEmpty(col(rec, idx, "TemplateReference"), col(rec, idx, "DltTemplateId")),
		VariablesValue:     col(rec, idx, "VariablesValue"),
		Link:               firstNonEmpty(col(rec, idx, "Link"), col(rec, idx, "PaymentLink")),
		Tag1:               col(rec, idx, "Tag1"),
		Tag2:               col(rec, idx, "Tag2"),
		DynamicMobile:      col(rec, idx, "DynamicMobile"),
		Base:               col(rec, idx, "Base"),
		BatchId:            col(rec, idx, "BatchId"),
		UploadedBy:         col(rec, idx, "UploadedBy"),
		ApplicationNumber:  firstNonEmpty(col(rec, idx, "ApplicationNumber"), col(rec, idx, "LoanId")),
		CustomerName:       col(rec, idx, "CustomerName"),
		CampaignDate:       col(rec, idx, "CampaignDate"),
		CollectionSlot:     col(rec, idx, "CollectionSlot"),
		EmiAmount:          col(rec, idx, "EmiAmount"),
		DueDate:            col(rec, idx, "DueDate"),
		PaymentLink:        firstNonEmpty(col(rec, idx, "PaymentLink"), col(rec, idx, "Link")),
		TotalPayableAmount: col(rec, idx, "TotalPayableAmount"),
		TodayPayableAmount: col(rec, idx, "TodayPayableAmount"),
		SavingAmount:       col(rec, idx, "SavingAmount"),
		BounceCharge:       col(rec, idx, "BounceCharge"),
		ProcessName:        col(rec, idx, "ProcessName"),
		DeviceTokens:       splitDeviceTokens(col(rec, idx, "DeviceTokens")),
		UserId:             col(rec, idx, "UserId"),
		NotificationEvent:  col(rec, idx, "NotificationEvent"),
		DeepLink:           col(rec, idx, "DeepLink"),
		Description:        col(rec, idx, "Description"),
	}

	// Digits-only after normalizePhone; require Indian mobile length + leading 6–9.
	if len(row.Phone) != 10 || row.Phone[0] < '6' || row.Phone[0] > '9' {
		row.SkipReason = "invalid phone"
		return row
	}

	switch strings.TrimSpace(schema) {
	case SchemaZapCash:
		stageRaw := col(rec, idx, "Stage")
		if stageRaw == "" {
			row.SkipReason = "blank stage"
			return row
		}
		stage, err := strconv.ParseFloat(stageRaw, 64)
		if err != nil || stage <= 0 {
			row.SkipReason = "invalid stage"
			return row
		}
		row.Stage = stage
		if row.CollectionSlot == "" {
			row.CollectionSlot = "slot-1"
		}
		if row.ProcessName == "" {
			row.ProcessName = "zapcash"
		}
	case SchemaMarketingSMS:
		if row.Process == "" {
			row.SkipReason = "blank process"
			return row
		}
		if strings.TrimSpace(row.Vendor) == "" {
			row.SkipReason = "blank vendor"
			return row
		}
		if strings.TrimSpace(row.TemplateReference) == "" {
			row.SkipReason = "blank templateReference"
			return row
		}
	default:
		if row.Process == "" {
			row.SkipReason = "blank process"
			return row
		}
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

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func splitDeviceTokens(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == '|' || r == ';' })
	tokens := make([]string, 0, len(parts))
	for _, part := range parts {
		if token := strings.TrimSpace(part); token != "" {
			tokens = append(tokens, token)
		}
	}
	return tokens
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
