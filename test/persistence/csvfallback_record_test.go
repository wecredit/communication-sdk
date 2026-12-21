package persistence_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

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
