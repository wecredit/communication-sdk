package database_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func TestCsvWhatsappFallbackAuditTableDefault(t *testing.T) {
	prev := database.CsvWhatsappFallbackAuditTable()
	defer database.SetCsvWhatsappFallbackAuditTableName(prev)

	database.SetCsvWhatsappFallbackAuditTableName("")
	if got := database.CsvWhatsappFallbackAuditTable(); got != "CsvWhatsappFallbackAudit" {
		t.Fatalf("got %q", got)
	}
	database.SetCsvWhatsappFallbackAuditTableName("CustomAudit")
	if got := database.CsvWhatsappFallbackAuditTable(); got != "CustomAudit" {
		t.Fatalf("got %q", got)
	}
}

func TestInsertCsvWhatsappFallbackAuditRequiresDB(t *testing.T) {
	err := database.InsertCsvWhatsappFallbackAudit(nil, sdkModels.CommApiRequestBody{
		EventId: "csvfallback/job/1", SourceRowId: 1, ProcessName: "demo", Mobile: "9876543210",
	}, map[string]interface{}{"IsSent": true})
	if err == nil {
		t.Fatal("expected error when db nil")
	}
}
