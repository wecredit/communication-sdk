package database

import (
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"gorm.io/gorm"
)

const defaultCsvWhatsappFallbackAuditTable = "CsvWhatsappFallbackAudit"

var csvWhatsappFallbackAuditTableName = defaultCsvWhatsappFallbackAuditTable

// SetCsvWhatsappFallbackAuditTableName configures the audit table (from ENV at startup).
func SetCsvWhatsappFallbackAuditTableName(tableName string) {
	tableName = strings.TrimSpace(tableName)
	if tableName == "" {
		tableName = defaultCsvWhatsappFallbackAuditTable
	}
	csvWhatsappFallbackAuditTableName = tableName
}

// CsvWhatsappFallbackAuditTable returns the configured audit table name.
func CsvWhatsappFallbackAuditTable() string {
	name := strings.TrimSpace(csvWhatsappFallbackAuditTableName)
	if name == "" {
		return defaultCsvWhatsappFallbackAuditTable
	}
	return name
}

// CsvWhatsappFallbackAuditExists reports whether EventId already has an audit row.
func CsvWhatsappFallbackAuditExists(db *gorm.DB, eventID string) (bool, error) {
	if db == nil {
		return false, fmt.Errorf("communication database unavailable")
	}
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return false, fmt.Errorf("eventId is required")
	}
	table := CsvWhatsappFallbackAuditTable()
	var count int64
	err := db.Table(table).Where("EventId = ?", eventID).Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("csvfallback audit exists: %w", err)
	}
	return count > 0, nil
}

// IsMySQLTooManyConnections reports MySQL 1040 (and common wrapped text forms).
func IsMySQLTooManyConnections(err error) bool {
	if err == nil {
		return false
	}
	var myErr *mysqldriver.MySQLError
	if errors.As(err, &myErr) && myErr.Number == 1040 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "error 1040") || strings.Contains(msg, "too many connections")
}

func isMySQLTransientConn(err error) bool {
	if IsMySQLTooManyConnections(err) {
		return true
	}
	if err == nil {
		return false
	}
	var myErr *mysqldriver.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 2006, 2013: // server gone / lost connection
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "error 2006") ||
		strings.Contains(msg, "error 2013") ||
		strings.Contains(msg, "invalid connection")
}

const csvFallbackAuditInsertAttempts = 3

// InsertCsvWhatsappFallbackAudit inserts one terminal audit row (ACK gate for csvfallback).
// Duplicate EventId is treated as success (idempotent redelivery).
// MySQL 1040 / transient connection errors retry briefly so a multi-lakh drain
// does not immediately hold-ACK every message under pool pressure.
func InsertCsvWhatsappFallbackAudit(db *gorm.DB, data sdkModels.CommApiRequestBody, output map[string]interface{}) error {
	if db == nil {
		return fmt.Errorf("communication database unavailable for csvfallback audit")
	}

	jobName, lineNo := csvFallbackJobLine(data)

	status := "FAILED"
	if csvFallbackMapBool(output, "IsSent") {
		status = "SENT"
	}

	row := map[string]interface{}{
		"JobName":        jobName,
		"LineNo":         lineNo,
		"EventId":        strings.TrimSpace(data.EventId),
		"CommId":         strings.TrimSpace(data.CommId),
		"Process":        strings.TrimSpace(data.ProcessName),
		"Phone":          strings.TrimSpace(data.Mobile),
		"Vendor":         strings.TrimSpace(data.Vendor),
		"TemplateName":   strings.TrimSpace(data.TemplateReference),
		"AppId":          strings.TrimSpace(data.AppId),
		"VariablesValue": strings.TrimSpace(data.TemplateVariableValues),
		"Link":           strings.TrimSpace(data.PaymentLink),
		"Tag1":           strings.TrimSpace(data.Tag1),
		"Tag2":           strings.TrimSpace(data.Tag2),
		"DynamicMobile":  strings.TrimSpace(data.DynamicMobile),
		"BatchId":        strings.TrimSpace(data.BatchId),
		"UploadedBy":     strings.TrimSpace(data.UploadedBy),
		"Status":         status,
	}
	if output != nil {
		if v := csvFallbackMapString(output, "TransactionId"); v != "" {
			row["ProviderMessageId"] = v
		}
		if v := csvFallbackMapString(output, "ResponseMessage"); v != "" {
			msg := v
			if len(msg) > 500 {
				msg = msg[:500]
			}
			row["ErrorMessage"] = msg
			if status == "FAILED" {
				code := msg
				if len(code) > 64 {
					code = code[:64]
				}
				row["ErrorCode"] = code
			}
		}
		if v := csvFallbackMapString(output, "AppId"); v != "" {
			row["AppId"] = v
		}
	}

	var last error
	for attempt := 1; attempt <= csvFallbackAuditInsertAttempts; attempt++ {
		last = InsertData(CsvWhatsappFallbackAuditTable(), db, row)
		if last == nil {
			return nil
		}
		if strings.Contains(strings.ToLower(last.Error()), "duplicate") {
			return nil
		}
		if !isMySQLTransientConn(last) || attempt == csvFallbackAuditInsertAttempts {
			return last
		}
		time.Sleep(time.Duration(50*attempt) * time.Millisecond)
	}
	return last
}

// csvFallbackJobLine prefers SourceRowId for LineNo; JobName comes from EventId when shaped
// csvfallback/{job}/{run}/{line} or legacy csvfallback/{job}/{line}.
func csvFallbackJobLine(data sdkModels.CommApiRequestBody) (jobName string, lineNo int64) {
	lineNo = data.SourceRowId
	eventID := strings.TrimSpace(data.EventId)
	const prefix = "csvfallback/"
	if strings.HasPrefix(eventID, prefix) {
		parts := strings.Split(eventID[len(prefix):], "/")
		switch len(parts) {
		case 2:
			jobName = parts[0]
			if lineNo < 1 {
				lineNo = parsePositiveInt64(parts[1])
			}
		case 3:
			// Persist job only (run id is in EventId for claim uniqueness).
			jobName = parts[0]
			if lineNo < 1 {
				lineNo = parsePositiveInt64(parts[2])
			}
		}
	}
	if jobName == "" {
		jobName = strings.TrimSpace(data.ProcessName)
	}
	return jobName, lineNo
}

func parsePositiveInt64(raw string) int64 {
	var n int64
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int64(r-'0')
	}
	if n < 1 {
		return 0
	}
	return n
}

func csvFallbackMapString(data map[string]interface{}, key string) string {
	if data == nil {
		return ""
	}
	value, _ := data[key].(string)
	return strings.TrimSpace(value)
}

func csvFallbackMapBool(data map[string]interface{}, key string) bool {
	if data == nil {
		return false
	}
	switch value := data[key].(type) {
	case bool:
		return value
	case int:
		return value == 1
	case int64:
		return value == 1
	case float64:
		return value == 1
	default:
		return false
	}
}
