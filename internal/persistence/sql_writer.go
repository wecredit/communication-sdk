package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/internal/database"
	commredis "github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/variables"
	"gorm.io/gorm"
)

const (
	AuditSideInput  = commredis.AuditSideInput
	AuditSideOutput = commredis.AuditSideOutput
)

const sqlStatementTimeout = 30 * time.Second

const (
	smsBatchLimit      = 140
	whatsappBatchLimit = 70
	// zapCashCoreBatchLimit is the Redis XREAD/XAUTOCLAIM ceiling per writer
	// tick. 80 keeps morning WA/RCS drain ahead of ~17/s single-worker lag while
	// insertCoreAuditBatch still chunks under the 2100-parameter safety cap.
	zapCashCoreBatchLimit   = 80
	smsColumnCount          = 13
	apiEngineSMSColumnCount = 14
	whatsappColumnCount     = 21
	sqlServerParameterLimit = 2100
)

var safeTableName = regexp.MustCompile(`^[A-Za-z0-9_\.\[\]]+$`)
var marketingLocation = time.FixedZone("IST", 5*60*60+30*60)

func writeRecords(ctx context.Context, db *gorm.DB, records []Record) error {
	if len(records) == 0 {
		return nil
	}
	if db == nil {
		if IsZapCashCoreMapper(records[0].Mapper) {
			return fmt.Errorf("ZapCash Core database is unavailable")
		}
		if IsCsvFallbackMapper(records[0].Mapper) {
			return fmt.Errorf("communication Tech database is unavailable")
		}
		return fmt.Errorf("Marketing database is unavailable")
	}
	deduped := dedupeRecords(records)
	switch deduped[0].Mapper {
	case MapperMarketingSMS:
		return writeMarketingSMS(ctx, db, deduped)
	case MapperMarketingWhatsapp:
		return writeMarketingWhatsapp(ctx, db, deduped)
	case MapperApiEngineSMS:
		return writeApiEngineSMS(ctx, db, deduped)
	case MapperZapCashRcsCore, MapperZapCashWhatsappCore, MapperZapCashIvrCore, MapperZapCashPushCore:
		return writeZapCashCore(ctx, db, deduped)
	case MapperCsvFallback:
		return writeCsvFallback(ctx, db, deduped)
	default:
		return fmt.Errorf("unsupported persistence mapper %q", deduped[0].Mapper)
	}
}

func dedupeRecords(records []Record) []Record {
	seen := make(map[string]struct{}, len(records))
	result := make([]Record, 0, len(records))
	for _, record := range records {
		key := record.Mapper + "\x00" + record.Source + "\x00" + fmt.Sprint(record.SourceRowID) + "\x00" + record.Channel
		if record.Mapper == MapperMarketingWhatsapp {
			key = record.Mapper + "\x00" + fmt.Sprint(record.SourceRowID)
		}
		if IsApiEngineSMSMapper(record.Mapper) {
			key = record.Mapper + "\x00" + record.EventID
		}
		if IsZapCashCoreMapper(record.Mapper) {
			key = record.Mapper + "\x00" + record.CommID
		}
		if IsCsvFallbackMapper(record.Mapper) {
			key = record.Mapper + "\x00" + record.EventID
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, record)
	}
	return result
}

// stampZapCashCoreCreatedOn sets Core Input/Output CreatedOn from sealed HitAt
// (not SQL flush time) so day windows match vendor accept time.
func stampZapCashCoreCreatedOn(row map[string]interface{}, hitAt time.Time) {
	if row == nil || hitAt.IsZero() {
		return
	}
	row["CreatedOn"] = hitAt
}

// StampZapCashCoreCreatedOnForTest exposes CreatedOn=HitAt stamping for tests.
func StampZapCashCoreCreatedOnForTest(row map[string]interface{}, hitAt time.Time) {
	stampZapCashCoreCreatedOn(row, hitAt)
}

func writeZapCashCore(ctx context.Context, db *gorm.DB, records []Record) error {
	if len(records) > zapCashCoreBatchLimit {
		return fmt.Errorf("ZapCash Core persistence batch exceeds limit %d", zapCashCoreBatchLimit)
	}
	rowsByTable := make(map[string][]map[string]interface{})
	marksByTable := make(map[string][]auditMark)
	claimFields := make([]string, 0, len(records))
	claimFieldSet := make(map[string]struct{}, len(records))
	for _, record := range records {
		field := strings.TrimSpace(record.AuditKey)
		if field == "" {
			field = strings.TrimSpace(record.EventID)
		}
		if field == "" {
			continue
		}
		if _, exists := claimFieldSet[field]; exists {
			continue
		}
		claimFieldSet[field] = struct{}{}
		claimFields = append(claimFields, field)
	}

	claimMarkers := make(map[string]map[string]bool, len(claimFields))
	if len(claimFields) > 0 {
		claims, err := commredis.GetTerminalResults(commredis.RDB, config.Configs.CommIdempotentKey, claimFields)
		if err != nil {
			return fmt.Errorf("check Core audit markers: %w", err)
		}
		for index, field := range claimFields {
			claimMarkers[field] = map[string]bool{
				AuditSideInput:  commredis.AuditSideWritten(claims[index], AuditSideInput),
				AuditSideOutput: commredis.AuditSideWritten(claims[index], AuditSideOutput),
			}
		}
	}

	for _, record := range records {
		if !IsZapCashCoreMapper(record.Mapper) || record.CommID == "" || record.HitAt.IsZero() {
			return fmt.Errorf("invalid ZapCash Core persistence record")
		}
		inputTable, outputTable, err := zapCashCoreTables(record.Mapper)
		if err != nil {
			return err
		}
		input, err := unmarshalAuditMap(record.InputJSON)
		if err != nil {
			return fmt.Errorf("decode input audit: %w", err)
		}
		outputs, err := unmarshalAuditMaps(record.OutputJSON)
		if err != nil {
			return fmt.Errorf("decode output audit: %w", err)
		}

		field := strings.TrimSpace(record.AuditKey)
		if field == "" {
			field = strings.TrimSpace(record.EventID)
		}

		type sideRow struct {
			table, name string
			row         map[string]interface{}
		}

		sides := make([]sideRow, 0, 1+len(outputs))
		if input != nil {
			sides = append(sides, sideRow{table: inputTable, name: AuditSideInput, row: input})
		}

		for _, output := range outputs {
			if output == nil {
				continue
			}
			sides = append(sides, sideRow{table: outputTable, name: AuditSideOutput, row: output})
		}

		writtenSides := claimMarkers[field]

		for _, side := range sides {
			if side.row == nil {
				continue
			}
			if field != "" && writtenSides[side.name] {
				continue
			}

			side.row["CommId"] = record.CommID
			// Async writers insert after send; stamp CreatedOn from sealed HitAt
			// so Core day windows match vendor accept time, not SQL flush time.
			stampZapCashCoreCreatedOn(side.row, record.HitAt)
			rowsByTable[side.table] = append(rowsByTable[side.table], side.row)
			marksByTable[side.table] = append(marksByTable[side.table], auditMark{field: field, side: side.name})
		}
	}

	for table, rows := range rowsByTable {
		if err := insertCoreAuditBatch(ctx, db, table, rows); err != nil {
			return err
		}
		marks := marksByTable[table]
		fields := make([]string, 0, len(marks))
		sides := make([]string, 0, len(marks))
		for _, mark := range marks {
			if mark.field == "" {
				continue
			}
			fields = append(fields, mark.field)
			sides = append(sides, mark.side)
		}
		if err := commredis.MarkAuditSidesWrittenBatch(commredis.RDB, config.Configs.CommIdempotentKey, fields, sides); err != nil {
			return fmt.Errorf("mark Core audit batch for table %s: %w", table, err)
		}
	}
	return nil
}

type auditMark struct{ field, side string }

func zapCashCoreTables(mapper string) (inputTable, outputTable string, err error) {
	switch mapper {
	case MapperZapCashRcsCore:
		inputTable, err = approvedTable(config.Configs.SdkRcsInputTable)
		if err != nil {
			return "", "", err
		}

		outputTable, err = approvedTable(config.Configs.RcsOutputTable)
		return inputTable, outputTable, err
	case MapperZapCashWhatsappCore:
		inputTable, err = approvedTable(config.Configs.SdkWhatsappInputTable)
		if err != nil {
			return "", "", err
		}
		outputTable, err = approvedTable(config.Configs.WhatsappOutputTable)
		return inputTable, outputTable, err
	case MapperZapCashIvrCore:
		inputTable, err = approvedTable(config.Configs.SdkIvrInputTable)
		if err != nil {
			return "", "", err
		}
		outputTable, err = approvedTable(config.Configs.IvrOutputTable)
		return inputTable, outputTable, err
	case MapperZapCashPushCore:
		inputTable, err = approvedTable(config.Configs.PushInputAuditTable)
		if err != nil {
			return "", "", err
		}
		outputTable, err = approvedTable(config.Configs.PushOutputTable)
		return inputTable, outputTable, err
	default:
		return "", "", fmt.Errorf("unsupported zapcash core mapper %q", mapper)
	}
}

func apiEngineSMSOutputTable(client string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(client)) {
	case "api-engine-trustfin":
		return approvedTable(variables.ApiEngineTrustfinSMSOutputTable)
	case "api-engine-wecredit":
		return approvedTable(variables.ApiEngineWeCreditSMSOutputTable)
	default:
		return "", fmt.Errorf("unsupported api-engine SMS client %q", client)
	}
}

func writeApiEngineSMS(ctx context.Context, db *gorm.DB, records []Record) error {
	if len(records) == 0 {
		return nil
	}
	client := strings.TrimSpace(records[0].Client)
	for _, record := range records[1:] {
		if !strings.EqualFold(strings.TrimSpace(record.Client), client) {
			return fmt.Errorf("api-engine SMS persistence batch mixes clients %q and %q", client, record.Client)
		}
	}
	table, err := apiEngineSMSOutputTable(client)
	if err != nil {
		return err
	}
	if len(records) > smsBatchLimit || len(records)*apiEngineSMSColumnCount > sqlServerParameterLimit {
		return fmt.Errorf("api-engine SMS persistence batch exceeds SQL Server parameter limit")
	}

	rows := make([]string, 0, len(records))
	args := make([]interface{}, 0, len(records)*apiEngineSMSColumnCount)
	for _, record := range records {
		if !IsApiEngineSMSMapper(record.Mapper) || record.EventID == "" || record.Mobile == "" || record.HitAt.IsZero() {
			return fmt.Errorf("invalid api-engine SMS persistence record")
		}
		isSent := 0
		if record.IsSent {
			isSent = 1
		}
		dltID := int64(0)
		if ref := strings.TrimSpace(record.TemplateReference); ref != "" && ref != "<nil>" {
			if parsed, parseErr := strconv.ParseInt(ref, 10, 64); parseErr == nil {
				dltID = parsed
			}
		}
		apiSource := strings.ToLower(strings.TrimSpace(record.Vendor)) + "_api_engine"
		respMsg := strings.TrimSpace(record.ErrorMessage)
		if len(respMsg) > 500 {
			respMsg = respMsg[:500]
		}
		rows = append(rows, "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
		args = append(args,
			record.Mobile, nullString(record.Process), nullString(record.Vendor), nullString(record.TransactionID),
			isSent, nullInt64(dltID), nullString(apiSource), nullString(record.Client),
			nullString(record.EventID), nullString(record.CommID), record.HitAt.In(marketingLocation),
			nullString(respMsg), nullString(record.Tag1), nullString(record.Tag2),
		)
	}
	query := fmt.Sprintf(`INSERT INTO %s
(mobile, process, vendor, transaction_id, is_sent, dlt_template_id, api_source, client, event_id, comm_id, hit_time, response_message, account_name, sender_id)
VALUES %s`, table, strings.Join(rows, ","))
	return executeBatch(ctx, db, query, args)
}

func nullInt64(value int64) interface{} {
	if value == 0 {
		return nil
	}
	return value
}

func writeCsvFallback(ctx context.Context, db *gorm.DB, records []Record) error {
	rows, err := CsvFallbackAuditRows(records)
	if err != nil {
		return err
	}
	tables := make([]string, 0, len(rows))
	for table := range rows {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	for _, table := range tables {
		if err := insertCsvFallbackAuditBatch(ctx, db, table, rows[table]); err != nil {
			return err
		}
	}
	return nil
}

// CsvFallbackAuditRows groups stream records into audit rows per Tech table.
func CsvFallbackAuditRows(records []Record) (map[string][]map[string]interface{}, error) {
	rows := make(map[string][]map[string]interface{})
	for _, record := range records {
		if !IsCsvFallbackMapper(record.Mapper) || strings.TrimSpace(record.EventID) == "" {
			return nil, fmt.Errorf("invalid csvfallback persistence record")
		}
		table, err := approvedTable(record.AuditKey)
		if err != nil {
			return nil, fmt.Errorf("csvfallback persistence record audit table: %w", err)
		}
		if !csvfallback.IsAuditTable(table) {
			return nil, fmt.Errorf("csvfallback persistence record audit table %q is not a lane audit table", table)
		}
		data := sdkModels.CommApiRequestBody{
			EventId:                record.EventID,
			CommId:                 record.CommID,
			ProcessName:            record.Process,
			Mobile:                 record.Mobile,
			Vendor:                 record.Vendor,
			TemplateReference:      record.TemplateReference,
			AppId:                  record.AppID,
			TemplateVariableValues: record.VariablesValue,
			Tag1:                   record.Tag1,
			Tag2:                   record.Tag2,
			DynamicMobile:          record.DynamicMobile,
			Source:                 record.Source,
			SourceRowId:            record.SourceRowID,
		}
		// Entries enqueued before the audit body existed keep the rebuild above.
		if strings.TrimSpace(record.InputJSON) != "" {
			if err := json.Unmarshal([]byte(record.InputJSON), &data); err != nil {
				return nil, fmt.Errorf("csvfallback audit body: %w", err)
			}
		}
		output := map[string]interface{}{
			"IsSent":          record.IsSent,
			"TransactionId":   firstNonBlank(record.ProviderMessageID, record.TransactionID),
			"ResponseMessage": record.ErrorMessage,
			"AppId":           record.AppID,
		}
		rows[table] = append(rows[table], database.CsvFallbackAuditRow(table, data, output))
	}
	return rows, nil
}

// insertCsvFallbackAuditBatch writes multi-VALUES chunks in one transaction.
// A duplicate EventId (redelivered stream entry) keeps the existing row.
func insertCsvFallbackAuditBatch(parent context.Context, db *gorm.DB, table string, rows []map[string]interface{}) error {
	if len(rows) == 0 {
		return nil
	}
	columns := csvFallbackAuditColumns(rows)
	chunkSize := coreAuditBatchRowLimit(len(columns))
	ctx, cancel := context.WithTimeout(parent, sqlStatementTimeout)
	defer cancel()
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(rows); start += chunkSize {
			end := start + chunkSize
			if end > len(rows) {
				end = len(rows)
			}
			query, args := CsvFallbackAuditInsert(table, columns, rows[start:end])
			if err := tx.Exec(query, args...).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func csvFallbackAuditColumns(rows []map[string]interface{}) []string {
	columnSet := make(map[string]struct{})
	for _, row := range rows {
		for column := range row {
			columnSet[column] = struct{}{}
		}
	}
	columns := make([]string, 0, len(columnSet))
	for column := range columnSet {
		columns = append(columns, column)
	}
	sort.Strings(columns)
	return columns
}

// CsvFallbackAuditInsert builds one multi-row INSERT; a column missing from a
// row is written as NULL (every optional audit column is nullable).
func CsvFallbackAuditInsert(table string, columns []string, rows []map[string]interface{}) (string, []interface{}) {
	values := make([]string, 0, len(rows))
	args := make([]interface{}, 0, len(rows)*len(columns))
	placeholders := "(" + strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",") + ")"
	for _, row := range rows {
		for _, column := range columns {
			args = append(args, row[column])
		}
		values = append(values, placeholders)
	}
	query := fmt.Sprintf("INSERT INTO %s (%s) VALUES %s ON DUPLICATE KEY UPDATE EventId = EventId",
		table, strings.Join(columns, ","), strings.Join(values, ","))
	return query, args
}

func writeMarketingSMS(ctx context.Context, db *gorm.DB, records []Record) error {
	if len(records) == 0 {
		return nil
	}
	client := strings.TrimSpace(records[0].Client)
	for _, record := range records[1:] {
		if !strings.EqualFold(strings.TrimSpace(record.Client), client) {
			return fmt.Errorf("SMS persistence batch mixes clients %q and %q", client, record.Client)
		}
	}
	_, trackingTable := config.MarketingSMSTablesForClient(client)
	table, err := approvedTable(trackingTable)
	if err != nil {
		return err
	}
	if len(records) > smsBatchLimit || len(records)*smsColumnCount > sqlServerParameterLimit {
		return fmt.Errorf("SMS persistence batch exceeds SQL Server parameter limit")
	}
	rows := make([]string, 0, len(records))
	args := make([]interface{}, 0, len(records)*smsColumnCount)
	for _, record := range records {
		if record.Mapper != MapperMarketingSMS || record.SourceRowID < 1 || record.Source == "" || record.HitAt.IsZero() {
			return fmt.Errorf("invalid SMS persistence record")
		}
		rows = append(rows, "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, SYSDATETIME(), ?)")
		args = append(args,
			record.Source, record.SourceRowID, "SMS", nullString(record.Client), nullString(record.Vendor),
			nullString(record.Process), nullString(record.EventID), nullString(record.CommID),
			nullString(record.TransactionID), record.Outcome, nullString(record.ErrorMessage),
			nullString(record.TemplateReference), record.HitAt.In(marketingLocation),
		)
	}
	query := fmt.Sprintf(`INSERT INTO %s
([Source], SourceRowId, Channel, Client, Vendor, Process, EventId, CommId, TransactionId, Outcome, ErrorMessage, TemplateReference, CreatedOn, UpdatedOn)
	VALUES %s`, table, strings.Join(rows, ","))
	return executeBatch(ctx, db, query, args)
}

func writeMarketingWhatsapp(ctx context.Context, db *gorm.DB, records []Record) error {
	if len(records) == 0 {
		return nil
	}
	client := strings.TrimSpace(records[0].Client)
	for _, record := range records[1:] {
		if !strings.EqualFold(strings.TrimSpace(record.Client), client) {
			return fmt.Errorf("WhatsApp persistence batch mixes clients %q and %q", client, record.Client)
		}
	}
	table, err := approvedTable(config.WhatsappMarketingOutputTableForClient(client))
	if err != nil {
		return err
	}
	if len(records) > whatsappBatchLimit || len(records)*whatsappColumnCount > sqlServerParameterLimit {
		return fmt.Errorf("WhatsApp persistence batch exceeds SQL Server parameter limit")
	}
	rows := make([]string, 0, len(records))
	args := make([]interface{}, 0, len(records)*whatsappColumnCount)
	for _, record := range records {
		if record.Mapper != MapperMarketingWhatsapp || record.SourceRowID < 1 || record.HitAt.IsZero() {
			return fmt.Errorf("invalid WhatsApp persistence record")
		}
		rows = append(rows, "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
		args = append(args,
			record.SourceRowID, nullString(record.EventID), nullString(record.CommID), nullString(record.Mobile),
			nullString(record.Vendor), nullString(record.Process), nullString(record.Client), nullString(record.TemplateReference),
			nullString(record.AppID), nullString(record.TransactionID), nullString(record.ProviderMessageID), record.IsSent,
			nullString(record.ErrorMessage), record.HitAt.In(marketingLocation), nullString(record.Tag1), nullString(record.Tag2),
			nullString(record.DynamicMobile), nullString(record.VariablesValue), nullableTime(record.ScheduledAt),
			nullString(record.RawPayload), nullString(record.RawResponse),
		)
	}
	query := fmt.Sprintf(`INSERT INTO %s
(SourceRowId, EventId, CommId, Mobile, Vendor, Process, Client, TemplateName, AppId, TransactionId, MessageId, IsSent, ResponseMessage, HitTime, Tag1, Tag2, DynamicMobile, VariablesValue, ScheduledAt, RawPayload, RawResponse)
	VALUES %s`, table, strings.Join(rows, ","))
	return executeBatch(ctx, db, query, args)
}

func executeBatch(parent context.Context, db *gorm.DB, query string, args []interface{}) error {
	ctx, cancel := context.WithTimeout(parent, sqlStatementTimeout)
	defer cancel()
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Exec(query, args...).Error
	})
}

// Core rows are inserted in multi-VALUES chunks sized by expanded-row parameter
// count (PUSH fans one stream record into many token outputs). Chunks share one
// transaction so a mid-batch failure does not leave unmarked partial inserts.
// The async stream record remains pending if the statement fails.
func insertCoreAuditBatch(parent context.Context, db *gorm.DB, table string, rows []map[string]interface{}) error {
	if len(rows) == 0 {
		return nil
	}
	columnSet := make(map[string]struct{})
	for _, row := range rows {
		for column := range row {
			columnSet[column] = struct{}{}
		}
	}
	columns := make([]string, 0, len(columnSet))
	for column := range columnSet {
		columns = append(columns, column)
	}
	sort.Strings(columns)

	chunkSize := coreAuditBatchRowLimit(len(columns))
	ctx, cancel := context.WithTimeout(parent, sqlStatementTimeout)
	defer cancel()
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(rows); start += chunkSize {
			end := start + chunkSize
			if end > len(rows) {
				end = len(rows)
			}

			chunk := rows[start:end]
			values := make([]string, 0, len(chunk))
			args := make([]interface{}, 0, len(chunk)*len(columns))
			for _, row := range chunk {
				placeholders := make([]string, len(columns))
				for i, column := range columns {
					placeholders[i] = "?"
					args = append(args, row[column])
				}
				values = append(values, "("+strings.Join(placeholders, ",")+")")
			}
			query := fmt.Sprintf("INSERT INTO %s (%s) VALUES %s", table, strings.Join(columns, ","), strings.Join(values, ","))
			if err := tx.Exec(query, args...).Error; err != nil {
				return err
			}
		}

		return nil
	})
}

// coreAuditBatchRowLimit caps rows so each INSERT stays under the 2,100-parameter
// budget used by Marketing SMS/WhatsApp writers (safe for MySQL Core too when
// PUSH expands one CommId into many token rows).
func coreAuditBatchRowLimit(columnCount int) int {
	if columnCount < 1 {
		return 1
	}

	limit := sqlServerParameterLimit / columnCount
	if limit < 1 {
		return 1
	}

	return limit
}

// CoreAuditBatchRowLimitForTest exposes the insert chunk size for black-box tests.
func CoreAuditBatchRowLimitForTest(columnCount int) int {
	return coreAuditBatchRowLimit(columnCount)
}

// BatchLimit exposes the stable per-mapper read/write ceiling for startup and
// black-box tests. It does not alter the Redis record contract.
func BatchLimit(mapper string) int64 {
	switch mapper {
	case MapperMarketingSMS, MapperApiEngineSMS:
		return smsBatchLimit
	case MapperZapCashRcsCore, MapperZapCashWhatsappCore, MapperZapCashIvrCore, MapperZapCashPushCore:
		return zapCashCoreBatchLimit
	default:
		return whatsappBatchLimit
	}
}

func BatchParameterCount(mapper string) int {
	switch mapper {
	case MapperMarketingSMS:
		return smsBatchLimit * smsColumnCount
	case MapperApiEngineSMS:
		return smsBatchLimit * apiEngineSMSColumnCount
	case MapperZapCashRcsCore, MapperZapCashWhatsappCore, MapperZapCashIvrCore, MapperZapCashPushCore:
		// Core writers chunk by expanded rows × columns; the record batch ceiling
		// stays zapCashCoreBatchLimit and each INSERT stays ≤2100 parameters.
		return sqlServerParameterLimit
	default:
		return whatsappBatchLimit * whatsappColumnCount
	}
}

func approvedTable(table string) (string, error) {
	table = strings.TrimSpace(table)
	if table == "" || !safeTableName.MatchString(table) {
		return "", fmt.Errorf("invalid configured persistence table %q", table)
	}
	return table, nil
}

func nullString(value string) interface{} {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return nil
}

func nullableTime(value *time.Time) interface{} {
	if value == nil || value.IsZero() {
		return nil
	}
	return *value
}
