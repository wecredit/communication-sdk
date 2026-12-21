package database

import (
	"fmt"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"gorm.io/gorm"
)

// InsertCsvFallbackAudit inserts one terminal audit row into the lane table.
// Duplicate EventId is treated as success (idempotent redelivery).
func InsertCsvFallbackAudit(db *gorm.DB, table string, data sdkModels.CommApiRequestBody, output map[string]interface{}) error {
	if db == nil {
		return fmt.Errorf("communication database unavailable for csvfallback audit")
	}
	table = strings.TrimSpace(table)
	if table == "" {
		return fmt.Errorf("csvfallback audit table is required")
	}
	row := CsvFallbackAuditRow(table, data, output)

	var last error
	for attempt := 1; attempt <= csvFallbackAuditInsertAttempts; attempt++ {
		last = InsertData(table, db, row)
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

// CsvFallbackAuditRow maps one terminal CSV send onto the lane audit table columns.
func CsvFallbackAuditRow(table string, data sdkModels.CommApiRequestBody, output map[string]interface{}) map[string]interface{} {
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
	// Extended columns exist on new multi-lane tables only — not on legacy
	// CsvWhatsappFallbackAudit (WEC-128).
	if !csvFallbackAuditIsLegacyWhatsappTable(table) {
		row["TemplateReference"] = strings.TrimSpace(data.TemplateReference)
		row["ApplicationNumber"] = strings.TrimSpace(data.ApplicationNumber)
		row["CustomerName"] = strings.TrimSpace(data.CustomerName)
		row["CampaignDate"] = strings.TrimSpace(data.CampaignDate)
		row["CollectionSlot"] = strings.TrimSpace(data.CollectionSlot)
		if data.Stage != 0 {
			row["Stage"] = data.Stage
		}
	}
	// One ZapCash table serves the WhatsApp, RCS, PUSH and IVR lanes.
	if strings.EqualFold(strings.TrimSpace(data.Client), "zapcash") {
		row["Channel"] = strings.ToUpper(strings.TrimSpace(data.Channel))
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
	return row
}

func csvFallbackAuditIsLegacyWhatsappTable(table string) bool {
	name := strings.TrimSpace(table)
	return strings.EqualFold(name, defaultCsvWhatsappFallbackAuditTable) ||
		strings.EqualFold(name, CsvWhatsappFallbackAuditTable())
}

// CsvFallbackAuditExists reports whether EventId already has an audit row in table.
func CsvFallbackAuditExists(db *gorm.DB, table, eventID string) (bool, error) {
	if db == nil {
		return false, fmt.Errorf("communication database unavailable")
	}
	table = strings.TrimSpace(table)
	eventID = strings.TrimSpace(eventID)
	if table == "" || eventID == "" {
		return false, fmt.Errorf("table and eventId are required")
	}
	var count int64
	err := db.Table(table).Where("EventId = ?", eventID).Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("csvfallback audit exists: %w", err)
	}
	return count > 0, nil
}
