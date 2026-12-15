package database_test

import (
	"errors"
	"fmt"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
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

func TestIsMySQLTooManyConnections(t *testing.T) {
	if database.IsMySQLTooManyConnections(nil) {
		t.Fatal("nil")
	}
	if database.IsMySQLTooManyConnections(errors.New("other")) {
		t.Fatal("other")
	}
	tooMany := &mysqldriver.MySQLError{Number: 1040, Message: "Too many connections"}
	if !database.IsMySQLTooManyConnections(tooMany) {
		t.Fatal("1040 typed")
	}
	wrapped := fmt.Errorf("audit: %w", tooMany)
	if !database.IsMySQLTooManyConnections(wrapped) {
		t.Fatal("1040 wrapped")
	}
	if !database.IsMySQLTooManyConnections(errors.New("Error 1040: Too many connections")) {
		t.Fatal("1040 text")
	}
}
