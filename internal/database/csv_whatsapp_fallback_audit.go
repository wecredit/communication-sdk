package database

import (
	"strings"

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
	return CsvFallbackAuditExists(db, CsvWhatsappFallbackAuditTable(), eventID)
}

// IsMySQLTooManyConnections reports MySQL 1040 from driver or wrapped text.
// Text match only — avoids a direct go-sql-driver/mysql import in this package.
func IsMySQLTooManyConnections(err error) bool {
	if err == nil {
		return false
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
	return InsertCsvFallbackAudit(db, CsvWhatsappFallbackAuditTable(), data, output)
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
