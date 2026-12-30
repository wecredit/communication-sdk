package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	redislib "github.com/redis/go-redis/v9"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/internal/models/redisModels"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

const (
	MapperMarketingSMS        = "marketing_sms_tracking_v1"
	MapperMarketingWhatsapp   = "marketing_whatsapp_output_v1"
	MapperApiEngineSMS        = "api_engine_sms_output_v1"
	MapperZapCashRcsCore      = "zapcash_rcs_core_v1"
	MapperZapCashWhatsappCore = "zapcash_whatsapp_core_v1"
	MapperZapCashIvrCore      = "zapcash_ivr_core_v1"
	MapperZapCashPushCore     = "zapcash_push_core_v1"
	MapperCsvFallback         = "csv_fallback_audit_v1"
)

// IsCsvFallbackMapper is true for Tech CSV Marketing-bypass audit writers.
func IsCsvFallbackMapper(mapper string) bool {
	return strings.TrimSpace(mapper) == MapperCsvFallback
}

var ErrMissingHitAt = errors.New("terminal result is missing HitAt")

// Record is the fixed Redis Streams persistence contract. It contains values,
// never table names or executable SQL.
type Record struct {
	Mapper            string
	EventID           string
	AuditKey          string
	Source            string
	SourceRowID       int64
	Channel           string
	Client            string
	Vendor            string
	Process           string
	CommID            string
	TransactionID     string
	ProviderMessageID string
	Outcome           string
	ErrorMessage      string
	TemplateReference string
	HitAt             time.Time
	Mobile            string
	AppID             string
	IsSent            bool
	Tag1              string
	Tag2              string
	DynamicMobile     string
	VariablesValue    string
	ScheduledAt       *time.Time
	RawPayload        string
	RawResponse       string
	// InputJSON / OutputJSON carry ZapCash Core channel audit maps. Table names
	// stay out of the stream; the mapper selects config table names at write time.
	InputJSON  string
	OutputJSON string
}

// IsZapCashCoreMapper is true for Core Input+Output stream mappers.
func IsZapCashCoreMapper(mapper string) bool {
	switch strings.TrimSpace(mapper) {
	case MapperZapCashRcsCore, MapperZapCashWhatsappCore, MapperZapCashIvrCore, MapperZapCashPushCore:
		return true
	default:
		return false
	}
}

// IsApiEngineSMSMapper is true for api-engine Marketing SMS output stream mappers.
func IsApiEngineSMSMapper(mapper string) bool {
	return strings.TrimSpace(mapper) == MapperApiEngineSMS
}

func MarketingSMSRecord(data sdkModels.CommApiRequestBody, output map[string]interface{}, terminal redisModels.MobileChannelRedisData) (Record, error) {
	hitAt, err := terminalHitAt(terminal)
	if err != nil {
		return Record{}, err
	}

	transactionID := firstNonBlank(terminal.ProviderMessageID, terminal.TransactionId, mapString(output, "TransactionId"))
	outcome := normalizeMarketingSMSTrackingOutcome(terminal.Outcome, mapString(output, "Outcome"), transactionID)

	normalized, err := database.NormalizeCommDispatchTrackingRow(database.CommDispatchTrackingRow{
		Source: strings.TrimSpace(data.Source), SourceRowId: data.SourceRowId, Channel: "SMS",
		Client: strings.ToLower(strings.TrimSpace(data.Client)), Vendor: strings.TrimSpace(data.Vendor),
		Process: strings.TrimSpace(data.ProcessName), EventId: strings.TrimSpace(data.EventId),
		CommId: strings.TrimSpace(data.CommId), TransactionId: transactionID, Outcome: outcome,
		ErrorMessage:      firstNonBlank(terminal.ErrorMessage, mapString(output, "ResponseMessage")),
		TemplateReference: strings.TrimSpace(data.TemplateReference),
	})
	if err != nil {
		return Record{}, err
	}

	return Record{
		Mapper:            MapperMarketingSMS,
		EventID:           normalized.EventId,
		Source:            normalized.Source,
		SourceRowID:       normalized.SourceRowId,
		Channel:           normalized.Channel,
		Client:            normalized.Client,
		Vendor:            normalized.Vendor,
		Process:           normalized.Process,
		CommID:            normalized.CommId,
		TransactionID:     normalized.TransactionId,
		ProviderMessageID: firstNonBlank(terminal.ProviderMessageID, transactionID),
		Outcome:           normalized.Outcome,
		ErrorMessage:      normalized.ErrorMessage,
		TemplateReference: normalized.TemplateReference,
		HitAt:             hitAt,
	}, nil
}

// ApiEngineSMSRecord builds the durable Marketing/TrustFin api_engine_*_sms_output
// stream entry. Tag1 carries AccountName; Tag2 carries SenderId (mapper-local).
func ApiEngineSMSRecord(data sdkModels.CommApiRequestBody, output map[string]interface{}, terminal redisModels.MobileChannelRedisData, accountName, senderID string) (Record, error) {
	hitAt, err := terminalHitAt(terminal)
	if err != nil {
		return Record{}, err
	}

	eventID := strings.TrimSpace(data.EventId)
	if eventID == "" {
		return Record{}, fmt.Errorf("api-engine SMS record requires EventId")
	}

	mobile := strings.TrimSpace(data.Mobile)
	if mobile == "" {
		return Record{}, fmt.Errorf("api-engine SMS record requires Mobile")
	}

	transactionID := firstNonBlank(terminal.ProviderMessageID, terminal.TransactionId, mapString(output, "TransactionId"))
	isSent := mapBool(output, "IsSent") || strings.EqualFold(terminal.Outcome, "submitted") || strings.EqualFold(terminal.Outcome, "sent")
	respMsg := firstNonBlank(terminal.ErrorMessage, mapString(output, "ResponseMessage"))
	dltRef := firstNonBlank(mapString(output, "DltTemplateId"), strings.TrimSpace(data.TemplateReference))
	vendor := firstNonBlank(strings.TrimSpace(data.Vendor), mapString(output, "Vendor"))

	return Record{
		Mapper:            MapperApiEngineSMS,
		EventID:           eventID,
		Source:            strings.TrimSpace(data.Source),
		Channel:           "SMS",
		Client:            channelHelper.InventoryClient(data.Client, data.Source),
		Vendor:            vendor,
		Process:           strings.TrimSpace(data.ProcessName),
		CommID:            strings.TrimSpace(data.CommId),
		TransactionID:     transactionID,
		ProviderMessageID: firstNonBlank(terminal.ProviderMessageID, transactionID),
		Outcome:           strings.TrimSpace(terminal.Outcome),
		ErrorMessage:      respMsg,
		TemplateReference: dltRef,
		HitAt:             hitAt,
		Mobile:            mobile,
		IsSent:            isSent,
		Tag1:              strings.TrimSpace(accountName),
		Tag2:              strings.TrimSpace(senderID),
	}, nil
}

// CsvFallbackRecord builds a Tech CSV audit stream entry.
// Client/Channel are the async lane keys (csvfallback / wecredit-whatsapp, …).
// AuditKey carries the Tech table name so the writer stays table-agnostic.
func CsvFallbackRecord(
	asyncClient, asyncChannel, auditTable string,
	data sdkModels.CommApiRequestBody,
	output map[string]interface{},
	terminal redisModels.MobileChannelRedisData,
) (Record, error) {
	hitAt, err := terminalHitAt(terminal)
	if err != nil {
		return Record{}, err
	}
	eventID := strings.TrimSpace(data.EventId)
	if eventID == "" {
		return Record{}, fmt.Errorf("csvfallback record requires EventId")
	}
	table := strings.TrimSpace(auditTable)
	if table == "" {
		return Record{}, fmt.Errorf("csvfallback record requires audit table")
	}
	transactionID := firstNonBlank(terminal.ProviderMessageID, terminal.TransactionId, mapString(output, "TransactionId"))
	isSent := mapBool(output, "IsSent") || strings.EqualFold(terminal.Outcome, "submitted") || strings.EqualFold(terminal.Outcome, "sent")
	auditJSON, err := json.Marshal(CsvFallbackAuditBody(data))
	if err != nil {
		return Record{}, fmt.Errorf("csvfallback audit body: %w", err)
	}
	return Record{
		InputJSON:         string(auditJSON),
		Mapper:            MapperCsvFallback,
		EventID:           eventID,
		AuditKey:          table,
		Source:            strings.TrimSpace(data.Source),
		SourceRowID:       data.SourceRowId,
		Channel:           strings.TrimSpace(asyncChannel),
		Client:            strings.TrimSpace(asyncClient),
		Vendor:            strings.TrimSpace(data.Vendor),
		Process:           strings.TrimSpace(data.ProcessName),
		CommID:            strings.TrimSpace(data.CommId),
		TransactionID:     transactionID,
		ProviderMessageID: firstNonBlank(terminal.ProviderMessageID, transactionID),
		Outcome:           strings.TrimSpace(terminal.Outcome),
		ErrorMessage:      firstNonBlank(terminal.ErrorMessage, mapString(output, "ResponseMessage")),
		TemplateReference: strings.TrimSpace(data.TemplateReference),
		HitAt:             hitAt,
		Mobile:            strings.TrimSpace(data.Mobile),
		AppID:             firstNonBlank(mapString(output, "AppId"), strings.TrimSpace(data.AppId)),
		IsSent:            isSent,
		Tag1:              strings.TrimSpace(data.Tag1),
		Tag2:              strings.TrimSpace(data.Tag2),
		DynamicMobile:     strings.TrimSpace(data.DynamicMobile),
		VariablesValue:    strings.TrimSpace(data.TemplateVariableValues),
	}, nil
}

// CsvFallbackAuditBody keeps only the request fields the Tech CSV audit row
// stores; device tokens and template bodies stay out of the stream.
func CsvFallbackAuditBody(data sdkModels.CommApiRequestBody) sdkModels.CommApiRequestBody {
	return sdkModels.CommApiRequestBody{
		EventId:                data.EventId,
		CommId:                 data.CommId,
		Client:                 data.Client,
		Channel:                data.Channel,
		ProcessName:            data.ProcessName,
		Mobile:                 data.Mobile,
		Vendor:                 data.Vendor,
		TemplateReference:      data.TemplateReference,
		AppId:                  data.AppId,
		TemplateVariableValues: data.TemplateVariableValues,
		PaymentLink:            data.PaymentLink,
		Tag1:                   data.Tag1,
		Tag2:                   data.Tag2,
		DynamicMobile:          data.DynamicMobile,
		BatchId:                data.BatchId,
		UploadedBy:             data.UploadedBy,
		Source:                 data.Source,
		SourceRowId:            data.SourceRowId,
		Stage:                  data.Stage,
		ApplicationNumber:      data.ApplicationNumber,
		CustomerName:           data.CustomerName,
		CampaignDate:           data.CampaignDate,
		CollectionSlot:         data.CollectionSlot,
	}
}

func MarketingWhatsappRecord(data sdkModels.CommApiRequestBody, output map[string]interface{}, terminal redisModels.MobileChannelRedisData) (Record, error) {
	hitAt, err := terminalHitAt(terminal)
	if err != nil {
		return Record{}, err
	}

	transactionID := firstNonBlank(terminal.ProviderMessageID, terminal.TransactionId, mapString(output, "TransactionId"))
	isSent := mapBool(output, "IsSent") || strings.EqualFold(terminal.Outcome, "submitted")
	record := Record{
		Mapper:            MapperMarketingWhatsapp,
		EventID:           strings.TrimSpace(data.EventId),
		SourceRowID:       data.SourceRowId,
		Channel:           "WHATSAPP",
		Client:            strings.ToLower(strings.TrimSpace(data.Client)),
		Vendor:            strings.TrimSpace(data.Vendor),
		Process:           strings.TrimSpace(data.ProcessName),
		CommID:            strings.TrimSpace(data.CommId),
		TransactionID:     transactionID,
		ProviderMessageID: firstNonBlank(terminal.ProviderMessageID, transactionID),
		Outcome:           strings.TrimSpace(terminal.Outcome),
		ErrorMessage:      firstNonBlank(terminal.ErrorMessage, mapString(output, "ResponseMessage")),
		TemplateReference: strings.TrimSpace(data.TemplateReference),
		HitAt:             hitAt,
		Mobile:            strings.TrimSpace(data.Mobile),
		AppID:             firstNonBlank(mapString(output, "AppId"), strings.TrimSpace(data.AppId)),
		IsSent:            isSent,
		Tag1:              strings.TrimSpace(data.Tag1),
		Tag2:              strings.TrimSpace(data.Tag2),
		DynamicMobile:     strings.TrimSpace(data.DynamicMobile),
		VariablesValue:    strings.TrimSpace(data.TemplateVariableValues),
		RawPayload:        mapRawString(output, "RawPayload"),
		RawResponse:       mapRawString(output, "RawResponse"),
	}

	if !data.ScheduledAt.IsZero() {
		scheduled := data.ScheduledAt
		record.ScheduledAt = &scheduled
	}

	return record, nil
}

// ZapCashCoreRecord builds one stream entry with both Core Input and Output maps.
func ZapCashCoreRecord(data sdkModels.CommApiRequestBody, input, output map[string]interface{}, terminal redisModels.MobileChannelRedisData) (Record, error) {
	hitAt, err := terminalHitAt(terminal)
	if err != nil {
		return Record{}, err
	}

	mapper, channel, err := zapCashCoreMapper(data.Channel)
	if err != nil {
		return Record{}, err
	}

	commID := strings.TrimSpace(data.CommId)
	if commID == "" {
		return Record{}, fmt.Errorf("zapcash core record requires CommId")
	}

	inputJSON, err := marshalAuditMap(input)
	if err != nil {
		return Record{}, fmt.Errorf("encode input audit: %w", err)
	}

	outputJSON, err := marshalAuditMap(output)
	if err != nil {
		return Record{}, fmt.Errorf("encode output audit: %w", err)
	}
	if inputJSON == "" && outputJSON == "" {
		return Record{}, fmt.Errorf("zapcash core record requires input or output audit")
	}

	transactionID := firstNonBlank(terminal.ProviderMessageID, terminal.TransactionId, mapString(output, "TransactionId"))
	outcome := strings.TrimSpace(terminal.Outcome)
	if outcome == "" {
		if mapBool(output, "IsSent") || transactionID != "" {
			outcome = "submitted"
		} else {
			outcome = "rejected"
		}
	}

	return Record{
		Mapper:            mapper,
		EventID:           strings.TrimSpace(data.EventId),
		AuditKey:          channelHelper.GenerateRedisKeyForRequest(data),
		SourceRowID:       data.SourceRowId,
		Channel:           channel,
		Client:            variables.ZapCash,
		Vendor:            strings.TrimSpace(data.Vendor),
		Process:           strings.TrimSpace(data.ProcessName),
		CommID:            commID,
		TransactionID:     transactionID,
		ProviderMessageID: firstNonBlank(terminal.ProviderMessageID, transactionID),
		Outcome:           outcome,
		ErrorMessage:      firstNonBlank(terminal.ErrorMessage, mapString(output, "ResponseMessage")),
		HitAt:             hitAt,
		Mobile:            strings.TrimSpace(data.Mobile),
		IsSent:            mapBool(output, "IsSent") || strings.EqualFold(outcome, "submitted"),
		InputJSON:         inputJSON,
		OutputJSON:        outputJSON,
	}, nil
}

func zapCashCoreMapper(channel string) (mapper, normalizedChannel string, err error) {
	switch strings.ToUpper(strings.TrimSpace(channel)) {
	case variables.RCS:
		return MapperZapCashRcsCore, variables.RCS, nil
	case variables.WhatsApp:
		return MapperZapCashWhatsappCore, variables.WhatsApp, nil
	case variables.IVR:
		return MapperZapCashIvrCore, variables.IVR, nil
	case variables.PUSH:
		return MapperZapCashPushCore, variables.PUSH, nil
	default:
		return "", "", fmt.Errorf("unsupported zapcash core channel %q", channel)
	}
}

// ZapCashPushCoreRecord builds one stream entry with Input plus a JSON array of
// per-token Output audits (PUSH is multi-device).
func ZapCashPushCoreRecord(data sdkModels.CommApiRequestBody, input map[string]interface{}, outputs []map[string]interface{}, terminal redisModels.MobileChannelRedisData) (Record, error) {
	hitAt, err := terminalHitAt(terminal)
	if err != nil {
		return Record{}, err
	}

	commID := strings.TrimSpace(data.CommId)
	if commID == "" {
		return Record{}, fmt.Errorf("zapcash core record requires CommId")
	}

	inputJSON, err := marshalAuditMap(input)
	if err != nil {
		return Record{}, fmt.Errorf("encode input audit: %w", err)
	}

	outputJSON, err := marshalAuditMaps(outputs)
	if err != nil {
		return Record{}, fmt.Errorf("encode output audits: %w", err)
	}

	if inputJSON == "" && outputJSON == "" {
		return Record{}, fmt.Errorf("zapcash core record requires input or output audit")
	}

	transactionID := firstNonBlank(terminal.ProviderMessageID, terminal.TransactionId)
	if transactionID == "" {
		for _, output := range outputs {
			if id := mapString(output, "ProviderMessageId"); id != "" {
				transactionID = id
				break
			}

			if id := mapString(output, "TransactionId"); id != "" {
				transactionID = id
				break
			}
		}
	}

	outcome := strings.TrimSpace(terminal.Outcome)
	isSent := false
	for _, output := range outputs {
		if mapBool(output, "IsSent") {
			isSent = true
			break
		}
	}

	if outcome == "" {
		if isSent || transactionID != "" {
			outcome = "submitted"
		} else {
			outcome = "rejected"
		}
	}

	errMsg := strings.TrimSpace(terminal.ErrorMessage)
	if errMsg == "" {
		for _, output := range outputs {
			if msg := mapString(output, "ResponseMessage"); msg != "" {
				errMsg = msg
				break
			}

			if msg := mapString(output, "ErrorCode"); msg != "" {
				errMsg = msg
				break
			}
		}
	}

	return Record{
		Mapper:            MapperZapCashPushCore,
		EventID:           strings.TrimSpace(data.EventId),
		AuditKey:          channelHelper.GenerateRedisKeyForRequest(data),
		SourceRowID:       data.SourceRowId,
		Channel:           variables.PUSH,
		Client:            variables.ZapCash,
		Vendor:            strings.TrimSpace(data.Vendor),
		Process:           strings.TrimSpace(data.ProcessName),
		CommID:            commID,
		TransactionID:     transactionID,
		ProviderMessageID: firstNonBlank(terminal.ProviderMessageID, transactionID),
		Outcome:           outcome,
		ErrorMessage:      errMsg,
		HitAt:             hitAt,
		Mobile:            strings.TrimSpace(data.Mobile),
		IsSent:            isSent || strings.EqualFold(outcome, "submitted"),
		InputJSON:         inputJSON,
		OutputJSON:        outputJSON,
	}, nil
}

func marshalAuditMap(row map[string]interface{}) (string, error) {
	if len(row) == 0 {
		return "", nil
	}

	raw, err := json.Marshal(row)
	if err != nil {
		return "", err
	}

	return string(raw), nil
}

func marshalAuditMaps(rows []map[string]interface{}) (string, error) {
	if len(rows) == 0 {
		return "", nil
	}

	raw, err := json.Marshal(rows)
	if err != nil {
		return "", err
	}

	return string(raw), nil
}

func unmarshalAuditMap(raw string) (map[string]interface{}, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "<nil>" {
		return nil, nil
	}

	var row map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		return nil, err
	}

	return row, nil
}

// unmarshalAuditMaps accepts a JSON array of audit maps, or a single map for
// backward-compatible one-output ZapCash lanes.
func unmarshalAuditMaps(raw string) ([]map[string]interface{}, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "<nil>" {
		return nil, nil
	}

	if strings.HasPrefix(raw, "[") {
		var rows []map[string]interface{}
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			return nil, err
		}
		return rows, nil
	}

	row, err := unmarshalAuditMap(raw)
	if err != nil {
		return nil, err
	}

	if row == nil {
		return nil, nil
	}

	return []map[string]interface{}{row}, nil
}

func terminalHitAt(terminal redisModels.MobileChannelRedisData) (time.Time, error) {
	raw := strings.TrimSpace(terminal.HitAt)
	if raw == "" {
		return time.Time{}, ErrMissingHitAt
	}

	hitAt, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid terminal HitAt: %w", err)
	}
	return hitAt, nil
}

func (r Record) streamValues() map[string]interface{} {
	values := map[string]interface{}{
		"mapper": r.Mapper, "event_id": r.EventID, "audit_key": r.AuditKey, "source": r.Source,
		"source_row_id": strconv.FormatInt(r.SourceRowID, 10), "channel": r.Channel,
		"client": r.Client, "vendor": r.Vendor, "process": r.Process,
		"comm_id": r.CommID, "transaction_id": r.TransactionID,
		"provider_message_id": r.ProviderMessageID, "outcome": r.Outcome,
		"error_message": r.ErrorMessage, "template_reference": r.TemplateReference,
		"hit_at": r.HitAt.Format(time.RFC3339Nano), "mobile": r.Mobile,
		"app_id": r.AppID, "is_sent": strconv.FormatBool(r.IsSent), "tag1": r.Tag1,
		"tag2": r.Tag2, "dynamic_mobile": r.DynamicMobile,
		"variables_value": r.VariablesValue, "raw_payload": r.RawPayload,
		"raw_response": r.RawResponse, "input_json": r.InputJSON, "output_json": r.OutputJSON,
	}
	if r.ScheduledAt != nil {
		values["scheduled_at"] = r.ScheduledAt.Format(time.RFC3339Nano)
	} else {
		values["scheduled_at"] = ""
	}
	return values
}

func recordFromMessage(message redislib.XMessage) (Record, error) {
	value := func(key string) string {
		v, ok := message.Values[key]
		if !ok || v == nil {
			return ""
		}
		return strings.TrimSpace(fmt.Sprint(v))
	}
	rawValue := func(key string) string {
		if message.Values[key] == nil {
			return ""
		}
		return fmt.Sprint(message.Values[key])
	}

	mapper := value("mapper")
	sourceRowRaw := value("source_row_id")
	var sourceRowID int64
	if sourceRowRaw != "" && sourceRowRaw != "<nil>" {
		parsed, err := strconv.ParseInt(sourceRowRaw, 10, 64)
		if err != nil {
			return Record{}, fmt.Errorf("invalid source_row_id %q", sourceRowRaw)
		}
		sourceRowID = parsed
	}

	hitAt, err := time.Parse(time.RFC3339Nano, value("hit_at"))
	if err != nil {
		return Record{}, fmt.Errorf("invalid hit_at: %w", err)
	}

	isSent, err := strconv.ParseBool(value("is_sent"))
	if err != nil {
		return Record{}, fmt.Errorf("invalid is_sent: %w", err)
	}

	record := Record{
		Mapper: mapper, EventID: value("event_id"), AuditKey: value("audit_key"), Source: value("source"),
		SourceRowID: sourceRowID, Channel: value("channel"), Client: value("client"),
		Vendor: value("vendor"), Process: value("process"), CommID: value("comm_id"),
		TransactionID: value("transaction_id"), ProviderMessageID: value("provider_message_id"),
		Outcome: value("outcome"), ErrorMessage: value("error_message"),
		TemplateReference: value("template_reference"), HitAt: hitAt, Mobile: value("mobile"),
		AppID: value("app_id"), IsSent: isSent, Tag1: value("tag1"), Tag2: value("tag2"),
		DynamicMobile: value("dynamic_mobile"), VariablesValue: value("variables_value"),
		RawPayload: rawValue("raw_payload"), RawResponse: rawValue("raw_response"),
		InputJSON: rawValue("input_json"), OutputJSON: rawValue("output_json"),
	}

	if raw := value("scheduled_at"); raw != "" {
		scheduled, parseErr := time.Parse(time.RFC3339Nano, raw)
		if parseErr != nil {
			return Record{}, fmt.Errorf("invalid scheduled_at: %w", parseErr)
		}
		record.ScheduledAt = &scheduled
	}

	switch record.Mapper {
	case MapperMarketingSMS, MapperMarketingWhatsapp:
		if record.SourceRowID < 1 {
			return Record{}, fmt.Errorf("invalid source_row_id %q", sourceRowRaw)
		}

	case MapperApiEngineSMS:
		if record.EventID == "" {
			return Record{}, fmt.Errorf("api-engine SMS record requires EventId")
		}
		if record.Mobile == "" {
			return Record{}, fmt.Errorf("api-engine SMS record requires Mobile")
		}

	case MapperZapCashRcsCore, MapperZapCashWhatsappCore, MapperZapCashIvrCore, MapperZapCashPushCore:
		if record.CommID == "" {
			return Record{}, fmt.Errorf("zapcash core record requires CommId")
		}

		if record.InputJSON == "" && record.OutputJSON == "" {
			return Record{}, fmt.Errorf("zapcash core record requires input or output audit")
		}

	case MapperCsvFallback:
		if record.EventID == "" {
			return Record{}, fmt.Errorf("csvfallback record requires EventId")
		}
		if strings.TrimSpace(record.AuditKey) == "" {
			return Record{}, fmt.Errorf("csvfallback record requires audit table")
		}

	default:
		return Record{}, fmt.Errorf("unsupported mapper %q", record.Mapper)
	}

	return record, nil
}

// normalizeMarketingSMSTrackingOutcome maps Redis / provider outcome tokens onto
// CommDispatchTracking values. Unknown tokens (including fmt.Sprint(nil) → "<nil>")
// must not reach NormalizeCommDispatchTrackingRow or async replay hold-ACKs forever.
func normalizeMarketingSMSTrackingOutcome(terminalOutcome, outputOutcome, transactionID string) string {
	outcome := strings.ToUpper(strings.TrimSpace(terminalOutcome))
	if isBlankOutcomeToken(outcome) {
		outcome = strings.ToUpper(strings.TrimSpace(outputOutcome))
	}
	if isBlankOutcomeToken(outcome) {
		if strings.TrimSpace(transactionID) != "" {
			return database.DispatchTrackingSent
		}
		return database.DispatchTrackingFailed
	}

	switch outcome {
	case "SUBMITTED", "ALREADY_DONE", "SENT":
		return database.DispatchTrackingSent
	case "FAILED_FINAL", "SKIPPED", "REJECTED", "FAILED", "UNKNOWN":
		return database.DispatchTrackingFailed
	case database.DispatchTrackingSkippedDuplicate:
		return database.DispatchTrackingSkippedDuplicate
	default:
		if strings.TrimSpace(transactionID) != "" {
			return database.DispatchTrackingSent
		}
		return database.DispatchTrackingFailed
	}
}

func isBlankOutcomeToken(value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || strings.EqualFold(value, "<nil>")
}

func mapString(values map[string]interface{}, key string) string {
	if values == nil {
		return ""
	}

	value, exists := values[key]
	if !exists || value == nil {
		return ""
	}

	return strings.TrimSpace(fmt.Sprint(value))
}

func mapRawString(values map[string]interface{}, key string) string {
	if values == nil || values[key] == nil {
		return ""
	}
	return fmt.Sprint(values[key])
}

func mapBool(values map[string]interface{}, key string) bool {
	switch value := values[key].(type) {
	case bool:
		return value
	case int:
		return value == 1
	case int64:
		return value == 1
	case float64:
		return value == 1
	case string:
		parsed, _ := strconv.ParseBool(strings.TrimSpace(value))
		return parsed || strings.TrimSpace(value) == "1"
	default:
		return false
	}
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
