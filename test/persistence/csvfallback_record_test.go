package persistence_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/internal/models/redisModels"
	"github.com/wecredit/communication-sdk/internal/persistence"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func TestCsvFallbackRecordCarriesCollectionFieldsWithoutTokens(t *testing.T) {
	data := sdkModels.CommApiRequestBody{
		EventId:           "csvfallback/zc-job/run/7",
		Client:            "zapcash",
		Channel:           "PUSH",
		Mobile:            "9876543210",
		ApplicationNumber: "APP-1",
		CustomerName:      "Asha",
		CampaignDate:      "2026-12-18",
		CollectionSlot:    "slot-1",
		Stage:             12.3,
		BatchId:           "batch-1",
		DeviceTokens:      []string{"secret-token"},
	}
	terminal := redisModels.MobileChannelRedisData{
		TransactionId: "fcm-1",
		Outcome:       "submitted",
		HitAt:         time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local).Format(time.RFC3339Nano),
	}
	record, err := persistence.CsvFallbackRecord("csvfallback", "zapcash-push", "CsvZapcashFallbackAudit", data, map[string]interface{}{"IsSent": true}, terminal)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(record.InputJSON, "secret-token") {
		t.Fatal("device tokens must stay out of the write stream")
	}
	var body sdkModels.CommApiRequestBody
	if err := json.Unmarshal([]byte(record.InputJSON), &body); err != nil {
		t.Fatal(err)
	}
	if body.Channel != "PUSH" || body.ApplicationNumber != "APP-1" || body.Stage != 12.3 || body.CollectionSlot != "slot-1" || body.BatchId != "batch-1" {
		t.Fatalf("audit body = %+v", body)
	}
}

func TestCsvFallbackAuditRowsBatchPerTable(t *testing.T) {
	hitAt := time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local).Format(time.RFC3339Nano)
	build := func(eventID, channel string, stage float64, sent bool) persistence.Record {
		t.Helper()
		data := sdkModels.CommApiRequestBody{
			EventId:           eventID,
			Client:            "zapcash",
			Channel:           channel,
			Mobile:            "9876543210",
			ApplicationNumber: "APP-1",
			Stage:             stage,
		}
		terminal := redisModels.MobileChannelRedisData{TransactionId: "txn-" + eventID, Outcome: "submitted", HitAt: hitAt}
		if !sent {
			terminal = redisModels.MobileChannelRedisData{ErrorMessage: "provider rejected", Outcome: "failed_final", HitAt: hitAt}
		}
		record, err := persistence.CsvFallbackRecord("csvfallback", "zapcash-rcs", "CsvZapcashFallbackAudit", data, map[string]interface{}{"IsSent": sent}, terminal)
		if err != nil {
			t.Fatal(err)
		}
		return record
	}

	rows, err := persistence.CsvFallbackAuditRows([]persistence.Record{
		build("csvfallback/zc/run/1", "RCS", 12, true),
		build("csvfallback/zc/run/2", "RCS", 0, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	table := rows["CsvZapcashFallbackAudit"]
	if len(rows) != 1 || len(table) != 2 {
		t.Fatalf("rows = %v, want two rows on CsvZapcashFallbackAudit", rows)
	}
	if table[0]["Status"] != "SENT" || table[1]["Status"] != "FAILED" {
		t.Fatalf("status = %v / %v", table[0]["Status"], table[1]["Status"])
	}

	columns := []string{"EventId", "Stage", "Status"}
	query, args := persistence.CsvFallbackAuditInsert("CsvZapcashFallbackAudit", columns, table)
	if !strings.Contains(query, "VALUES (?,?,?),(?,?,?)") || !strings.HasSuffix(query, "ON DUPLICATE KEY UPDATE EventId = EventId") {
		t.Fatalf("query = %s", query)
	}
	if len(args) != 6 || args[0] != "csvfallback/zc/run/1" || args[4] != nil {
		t.Fatalf("args = %v, want row-major values with NULL for a missing Stage", args)
	}
}

func TestCsvFallbackAuditRowsRejectsUnapprovedTable(t *testing.T) {
	record := persistence.Record{Mapper: persistence.MapperCsvFallback, EventID: "csvfallback/zc/run/1", AuditKey: "Users"}
	_, err := persistence.CsvFallbackAuditRows([]persistence.Record{record})
	if err == nil || !strings.Contains(err.Error(), "audit table") {
		t.Fatalf("err = %v, want unapproved audit table rejection", err)
	}
}

func TestTrustfinCsvSMSRegistersItsOwnAsyncAuditLane(t *testing.T) {
	lane := csvfallback.MustLane(csvfallback.LaneTrustfinSMS)
	token := csvfallback.AsyncClient + ":" + lane.AsyncChannel
	mapper, ok := persistence.SupportedChannelMapperForTest(token)
	if !ok || mapper != persistence.MapperCsvFallback {
		t.Fatalf("%s mapper = %q, registered=%v", token, mapper, ok)
	}
	if err := config.ValidateCommWriteWorkerOverrides(token + ":2"); err != nil {
		t.Fatal(err)
	}
	if lane.AuditTable() != "CsvTrustfinSmsFallbackAudit" || !csvfallback.IsAuditTable(lane.AuditTable()) {
		t.Fatalf("unexpected Trustfin SMS audit table %q", lane.AuditTable())
	}
}

func TestCsvFallbackWriteAffinityFollowsBusinessClient(t *testing.T) {
	for _, lane := range csvfallback.AllLanes() {
		key := csvfallback.AsyncClient + ":" + lane.AsyncChannel
		want := "wecredit"
		if lane.Schema == csvfallback.SchemaZapCash {
			want = "zapcash"
		}
		if got := persistence.WriteAffinityFamilyForTest(key); got != want {
			t.Errorf("%s affinity = %q, want %q", key, got, want)
		}
	}
}

func TestCsvFallbackRecordUsesOutputWhenTerminalSealFails(t *testing.T) {
	lane := csvfallback.MustLane(csvfallback.LaneZapCashRCS)
	data := sdkModels.CommApiRequestBody{EventId: "csvfallback/zc/run/1", Client: lane.Client, Channel: lane.Channel}
	terminal := redisModels.MobileChannelRedisData{HitAt: "2026-12-30T08:00:00Z"}
	for _, output := range []map[string]interface{}{
		{"IsSent": true, "TransactionId": "rcs-1", "ResponseMessage": ""},
		{"IsSent": false, "TransactionId": "", "ResponseMessage": "provider rejected"},
	} {
		record, err := persistence.CsvFallbackRecord(csvfallback.AsyncClient, lane.AsyncChannel, lane.AuditTable(), data, output, terminal)
		if err != nil {
			t.Fatal(err)
		}
		if record.IsSent != output["IsSent"] || record.TransactionID != output["TransactionId"] || record.ErrorMessage != output["ResponseMessage"] {
			t.Fatalf("record status=%v transaction=%q error=%q for output %v", record.IsSent, record.TransactionID, record.ErrorMessage, output)
		}
	}
}
