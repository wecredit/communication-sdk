package persistence_test

import (
	"strings"
	"testing"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/internal/models/redisModels"
	"github.com/wecredit/communication-sdk/internal/persistence"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func TestSupportedChannelIncludesApiEngineSMS(t *testing.T) {
	mapper, ok := persistence.SupportedChannelMapperForTest("api-engine-wecredit:sms")
	if !ok || mapper != persistence.MapperApiEngineSMS {
		t.Fatalf("api-engine-wecredit:sms mapper=%q ok=%v", mapper, ok)
	}
	mapper, ok = persistence.SupportedChannelMapperForTest("api-engine-trustfin:sms")
	if !ok || mapper != persistence.MapperApiEngineSMS {
		t.Fatalf("api-engine-trustfin:sms mapper=%q ok=%v", mapper, ok)
	}
}

func TestApiEngineSMSAsyncEnabledWithBudget(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })

	config.Configs.CommAsyncWriteChannels = "api-engine-wecredit:sms,api-engine-trustfin:sms"
	config.Configs.CommWriteStreamBudgetOverrides = "api-engine-wecredit:sms:20000,api-engine-trustfin:sms:20000"
	config.Configs.CommWriteWorkerOverrides = "api-engine-wecredit:sms:1,api-engine-trustfin:sms:1"

	if !persistence.AsyncEnabled(channelHelper.InventoryAPIEngineWeCredit, "SMS") {
		t.Fatal("api-engine-wecredit:sms must enable with channel + budget")
	}
	if !persistence.AsyncEnabled(channelHelper.InventoryAPIEngineTrustfin, "sms") {
		t.Fatal("api-engine-trustfin:sms must enable with channel + budget")
	}

	workers, err := config.CommWriteWorkerCount(config.Configs.CommWriteWorkerOverrides, channelHelper.InventoryAPIEngineTrustfin, "sms")
	if err != nil {
		t.Fatalf("CommWriteWorkerCount: %v", err)
	}
	if workers != 1 {
		t.Fatalf("workers = %d, want 1", workers)
	}

	config.Configs.CommWriteStreamBudgetOverrides = "api-engine-wecredit:sms:20000"
	if persistence.AsyncEnabled(channelHelper.InventoryAPIEngineTrustfin, "sms") {
		t.Fatal("trustfin inventory lane must stay off without its own stream budget")
	}
}

func TestApiEngineSMSRecord(t *testing.T) {
	hitAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	data := sdkModels.CommApiRequestBody{
		Client:      "trustfin",
		Source:      "apiengine",
		Channel:     "SMS",
		ProcessName: "trustfin_jetfund",
		EventId:     "apiengine-sms-ivr-1",
		CommId:      "comm-1",
		Mobile:      "9999999999",
		Vendor:      "PINNACLE",
	}
	terminal := redisModels.MobileChannelRedisData{
		TransactionId:     "txn-1",
		ProviderMessageID: "txn-1",
		Outcome:           "submitted",
		HitAt:             hitAt.Format(time.RFC3339Nano),
	}
	record, err := persistence.ApiEngineSMSRecord(data, map[string]interface{}{
		"IsSent": 1, "DltTemplateId": int64(1777), "ResponseMessage": "ok",
	}, terminal, "cleartrust-pinnacle-primary", "TRUSFN")
	if err != nil {
		t.Fatalf("ApiEngineSMSRecord: %v", err)
	}
	if record.Mapper != persistence.MapperApiEngineSMS {
		t.Fatalf("mapper=%q", record.Mapper)
	}
	if record.Client != channelHelper.InventoryAPIEngineTrustfin {
		t.Fatalf("client=%q", record.Client)
	}
	if record.EventID != "apiengine-sms-ivr-1" || !record.IsSent {
		t.Fatalf("event/isSent = %q %v", record.EventID, record.IsSent)
	}
	if record.Tag1 != "cleartrust-pinnacle-primary" || record.Tag2 != "TRUSFN" {
		t.Fatalf("account/sender tags = %q %q", record.Tag1, record.Tag2)
	}
	if record.TemplateReference != "1777" {
		t.Fatalf("dlt ref=%q", record.TemplateReference)
	}

	lock := persistence.BusinessLockKeyForTest("api-engine-trustfin:sms", record)
	if !strings.Contains(lock, "api-engine-trustfin:sms") {
		t.Fatalf("business lock = %q", lock)
	}
}

func TestApiEngineWriteAffinityIsMarketingFamily(t *testing.T) {
	if got := persistence.WriteAffinityFamilyForTest("api-engine-wecredit"); got != "wecredit" {
		t.Fatalf("api-engine-wecredit family = %q", got)
	}
	if got := persistence.WriteAffinityFamilyForTest("api-engine-trustfin"); got != "wecredit" {
		t.Fatalf("api-engine-trustfin family = %q", got)
	}
}
