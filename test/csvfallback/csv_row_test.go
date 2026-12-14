package csvfallback_test

import (
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/internal/csvfallback"
)

func TestStreamRowsSkipsInvalidPhone(t *testing.T) {
	raw := "Process,Phone,Vendor,TemplateName,AppId\n" +
		"demo,9876543210,SINCH,,\n" +
		"demo,123,SINCH,,\n" +
		"demo,9876543211,TIMES,tpl,app\n"
	var rows []csvfallback.Row
	err := csvfallback.StreamRows(strings.NewReader(raw), 0, func(row csvfallback.Row) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows=%d", len(rows))
	}
	if rows[0].SkipReason != "" || rows[0].Phone != "9876543210" {
		t.Fatalf("row0=%+v", rows[0])
	}
	if rows[1].SkipReason == "" {
		t.Fatal("expected invalid phone skip")
	}
	if rows[2].LineNo != 3 {
		t.Fatalf("lineNo=%d", rows[2].LineNo)
	}
}

func TestNormalizePhoneRejectsOverlong91Prefix(t *testing.T) {
	raw := "Process,Phone\n" +
		"demo,919876543210\n" + // valid 91 + 10
		"demo,919876543210999\n" + // overlong — must NOT become 8765432109
		"demo,9876543210\n"
	var rows []csvfallback.Row
	err := csvfallback.StreamRows(strings.NewReader(raw), 0, func(row csvfallback.Row) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows=%d", len(rows))
	}
	if rows[0].SkipReason != "" || rows[0].Phone != "9876543210" {
		t.Fatalf("row0=%+v", rows[0])
	}
	if rows[1].SkipReason == "" {
		t.Fatalf("expected overlong 91… to be skipped, got phone=%q", rows[1].Phone)
	}
	if rows[1].Phone == "8765432109" || rows[1].Phone == "9876543210" {
		t.Fatalf("overlong must not truncate into a valid mobile: %q", rows[1].Phone)
	}
	if rows[2].SkipReason != "" || rows[2].Phone != "9876543210" {
		t.Fatalf("row2=%+v", rows[2])
	}
}

func TestStreamRowsAcceptsUTF8BOMHeader(t *testing.T) {
	raw := "\ufeffProcess,Phone\n" +
		"demo,9876543210\n"
	var rows []csvfallback.Row
	err := csvfallback.StreamRows(strings.NewReader(raw), 0, func(row csvfallback.Row) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SkipReason != "" || rows[0].Phone != "9876543210" {
		t.Fatalf("rows=%+v", rows)
	}
}

func TestNormalizePhoneRejectsUnicodeDigit(t *testing.T) {
	// Nine ASCII digits + one Unicode digit (U+FF11 FULLWIDTH DIGIT ONE) must not
	// become a corrupted 10-byte "phone" that passes length checks.
	raw := "Process,Phone\n" +
		"demo,987654321\uFF11\n"
	var rows []csvfallback.Row
	err := csvfallback.StreamRows(strings.NewReader(raw), 0, func(row csvfallback.Row) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SkipReason == "" {
		t.Fatalf("expected unicode digit phone skip, got %+v", rows)
	}
	if len(rows[0].Phone) == 10 {
		t.Fatalf("unicode digit must not yield a 10-char phone: %q", rows[0].Phone)
	}
}

func TestStreamRowsResumeAfterLine(t *testing.T) {
	raw := "Process,Phone\n" +
		"demo,9876543210\n" +
		"demo,9876543211\n" +
		"demo,9876543212\n"
	var seen []int64
	err := csvfallback.StreamRows(strings.NewReader(raw), 1, func(row csvfallback.Row) error {
		seen = append(seen, row.LineNo)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != 2 || seen[1] != 3 {
		t.Fatalf("seen=%v", seen)
	}
}

func TestStreamRowsAcceptsMissingTrailingOptionalFields(t *testing.T) {
	// Header has optional columns; data row omits trailing fields (Excel/CSV common).
	raw := "Process,Phone,Vendor,TemplateName,AppId,Link\n" +
		"demo,9876543210,SINCH\n"
	var rows []csvfallback.Row
	err := csvfallback.StreamRows(strings.NewReader(raw), 0, func(row csvfallback.Row) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SkipReason != "" || rows[0].Phone != "9876543210" {
		t.Fatalf("rows=%+v", rows)
	}
	if rows[0].Vendor != "SINCH" || rows[0].TemplateName != "" || rows[0].AppId != "" || rows[0].Link != "" {
		t.Fatalf("optional fields should be empty: %+v", rows[0])
	}
}
