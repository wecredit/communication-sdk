package consumerServices_test

import (
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/internal/channels/sms"
	"github.com/wecredit/communication-sdk/internal/database"
	services "github.com/wecredit/communication-sdk/internal/services/consumerServices"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/models"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/variables"
	"gorm.io/gorm"
)

func TestIsApiEngineSMSDispatch(t *testing.T) {
	if !services.IsApiEngineSMSDispatch(sdkModels.CommApiRequestBody{
		Source: "apiengine", Channel: "SMS",
	}) {
		t.Fatal("expected apiengine SMS")
	}
	if services.IsApiEngineSMSDispatch(sdkModels.CommApiRequestBody{
		Source: "marketing", Channel: "SMS", SourceRowId: 1,
	}) {
		t.Fatal("marketing must not match apiengine")
	}
	if services.IsApiEngineSMSDispatch(sdkModels.CommApiRequestBody{
		Source: "apiengine", Channel: "WHATSAPP",
	}) {
		t.Fatal("WhatsApp must not match")
	}
}

func TestStampApiEngineInventoryClient(t *testing.T) {
	data := sdkModels.CommApiRequestBody{Client: "trustfin", Source: "apiengine", Channel: "SMS"}
	services.StampApiEngineInventoryClientForTest(&data)
	if data.Client != channelHelper.InventoryAPIEngineTrustfin {
		t.Fatalf("trustfin wire → %q", data.Client)
	}
	data = sdkModels.CommApiRequestBody{Client: "wecredit", Source: "apiengine", Channel: "SMS"}
	services.StampApiEngineInventoryClientForTest(&data)
	if data.Client != channelHelper.InventoryAPIEngineWeCredit {
		t.Fatalf("wecredit wire → %q", data.Client)
	}
	data = sdkModels.CommApiRequestBody{Client: channelHelper.InventoryAPIEngineTrustfin, Source: "apiengine", Channel: "SMS"}
	services.StampApiEngineInventoryClientForTest(&data)
	if data.Client != channelHelper.InventoryAPIEngineTrustfin {
		t.Fatalf("inventory identity must stay %q", data.Client)
	}
	data = sdkModels.CommApiRequestBody{Client: "trustfin", Source: "apiengine", Channel: "WHATSAPP"}
	services.StampApiEngineInventoryClientForTest(&data)
	if data.Client != "trustfin" {
		t.Fatalf("non-SMS apiengine must keep wire client, got %q", data.Client)
	}
	data = sdkModels.CommApiRequestBody{Client: "trustfin", Source: "marketing", Channel: "SMS"}
	services.StampApiEngineInventoryClientForTest(&data)
	if data.Client != "trustfin" {
		t.Fatalf("non-apiengine must not stamp, got %q", data.Client)
	}
}

func TestApiEngineSmsOutputTarget(t *testing.T) {
	prevWC := database.DBMarketing
	prevTF := database.DBTrustfinMarketing
	wcDB := &gorm.DB{}
	tfDB := &gorm.DB{}
	database.DBMarketing = wcDB
	database.DBTrustfinMarketing = tfDB
	t.Cleanup(func() {
		database.DBMarketing = prevWC
		database.DBTrustfinMarketing = prevTF
	})

	db, table := services.ApiEngineSmsOutputTargetForTest(channelHelper.InventoryAPIEngineWeCredit)
	if table != variables.ApiEngineWeCreditSMSOutputTable || db != wcDB {
		t.Fatalf("wecredit target db/table = %v %q", db, table)
	}
	db, table = services.ApiEngineSmsOutputTargetForTest(channelHelper.InventoryAPIEngineTrustfin)
	if table != variables.ApiEngineTrustfinSMSOutputTable || db != tfDB {
		t.Fatalf("trustfin target db/table = %v %q", db, table)
	}
	db, table = services.ApiEngineSmsOutputTargetForTest("wecredit")
	if db != nil || table != "" {
		t.Fatalf("plain wecredit must not map to api-engine output, got %v %q", db, table)
	}
}

func TestApiEngineSMSQueuesAndLanes(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs = models.Config{
		AwsQueueUrl:                     "https://sqs.example/priority",
		AwsWeCreditSmsQueueUrl:          "https://sqs.example/wecredit-sms",
		AwsApiEngineWeCreditSmsQueueUrl: "https://sqs.example/api-engine-wecredit-sms",
		AwsApiEngineTrustfinSmsQueueUrl: "https://sqs.example/api-engine-trustfin-sms",
	}

	got := services.ConsumerQueueURLs()
	wantContain := map[string]bool{
		"https://sqs.example/wecredit-sms":            false,
		"https://sqs.example/api-engine-wecredit-sms": false,
		"https://sqs.example/api-engine-trustfin-sms": false,
	}
	for _, u := range got {
		if _, ok := wantContain[u]; ok {
			wantContain[u] = true
		}
	}
	for u, found := range wantContain {
		if !found {
			t.Fatalf("missing queue %s in %#v", u, got)
		}
	}

	client, channel := services.QueuePersistenceLaneForTest("https://sqs.example/api-engine-wecredit-sms")
	if client != channelHelper.InventoryAPIEngineWeCredit || channel != "sms" {
		t.Fatalf("api-engine wecredit lane = %s:%s", client, channel)
	}
	client, channel = services.QueuePersistenceLaneForTest("https://sqs.example/api-engine-trustfin-sms")
	if client != channelHelper.InventoryAPIEngineTrustfin || channel != "sms" {
		t.Fatalf("api-engine trustfin lane = %s:%s", client, channel)
	}

	if services.QueueLaneRejectsClient("https://sqs.example/api-engine-trustfin-sms", "wecredit") == false {
		t.Fatal("WeCredit payload on trustfin api-engine SMS queue must be rejected")
	}
	if services.QueueLaneRejectsClient("https://sqs.example/api-engine-trustfin-sms", "trustfin") {
		t.Fatal("trustfin wire payload must be accepted on api-engine-trustfin lane")
	}
	if services.QueueLaneRejectsClient("https://sqs.example/api-engine-trustfin-sms", channelHelper.InventoryAPIEngineTrustfin) {
		t.Fatal("inventory client payload must be accepted on matching lane")
	}
	if services.QueueLaneRejectsClient("https://sqs.example/api-engine-wecredit-sms", "wecredit") {
		t.Fatal("wecredit wire payload must be accepted on api-engine-wecredit lane")
	}
}

func TestValidateConsumerQueueURLsRejectsApiEngineMarketingCollision(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	shared := "https://sqs.example/shared-sms"
	config.Configs = models.Config{
		AwsWeCreditSmsQueueUrl:          shared,
		AwsApiEngineWeCreditSmsQueueUrl: shared,
		AwsZapCashQueueUrl:              "https://sqs.example/zapcash",
	}
	if err := services.ValidateConsumerQueueURLs(); err == nil {
		t.Fatal("accepted api-engine WeCredit SMS URL equal to marketing WeCredit SMS URL")
	}

	config.Configs.AwsApiEngineWeCreditSmsQueueUrl = "https://sqs.example/api-engine-wecredit-sms"
	config.Configs.AwsApiEngineTrustfinSmsQueueUrl = "https://sqs.example/api-engine-trustfin-sms"
	config.Configs.AwsWeCreditSmsQueueUrl = "https://sqs.example/wecredit-sms"
	config.Configs.AwsQueueUrl = "https://sqs.example/priority"
	config.Configs.AwsWeCreditWhatsappQueueUrl = "https://sqs.example/wecredit-whatsapp"
	config.Configs.AwsTrustfinWhatsappQueueUrl = ""
	config.Configs.AwsZapCashWhatsappQueueUrl = ""
	config.Configs.AwsZapCashRcsQueueUrl = ""
	config.Configs.AwsZapCashIvrQueueUrl = ""
	config.Configs.AwsZapCashPushQueueUrl = ""
	if err := services.ValidateConsumerQueueURLs(); err != nil {
		t.Fatalf("rejected distinct api-engine SMS URLs: %v", err)
	}

	config.Configs.AwsApiEngineWeCreditSmsQueueUrl = config.Configs.AwsQueueUrl
	if err := services.ValidateConsumerQueueURLs(); err == nil {
		t.Fatal("accepted api-engine WeCredit SMS URL equal to AWS_QUEUE_URL")
	}
	config.Configs.AwsApiEngineWeCreditSmsQueueUrl = "https://sqs.example/api-engine-wecredit-sms"
	config.Configs.AwsApiEngineTrustfinSmsQueueUrl = config.Configs.AwsWeCreditWhatsappQueueUrl
	if err := services.ValidateConsumerQueueURLs(); err == nil {
		t.Fatal("accepted api-engine Trustfin SMS URL equal to WeCredit WhatsApp URL")
	}
}

func TestApiEngineEventIdDoesNotLookLikeMarketing(t *testing.T) {
	data := sdkModels.CommApiRequestBody{
		Client:  "wecredit",
		Channel: "SMS",
		Source:  "apiengine",
		EventId: "apiengine-sms-9",
	}
	if !services.IsApiEngineSMSDispatch(data) {
		t.Fatal("expected apiengine dispatch")
	}
	apiKey := channelHelper.GenerateRedisKeyForRequest(data)
	if apiKey != "apiengine-sms-9" {
		t.Fatalf("apiengine redis key = %q, want bare EventId", apiKey)
	}
	if channelHelper.IsMarketingCampaignRequest(data) {
		t.Fatal("apiengine-sms-* EventId must not classify as marketing campaign")
	}

	mKey := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Client: "wecredit", Channel: "SMS", Source: "marketing", SourceRowId: 9, EventId: "marketing-9",
	})
	if mKey != "marketing-9_wecredit_sms" {
		t.Fatalf("marketing redis key = %q", mKey)
	}
	if apiKey == mKey {
		t.Fatalf("apiengine/marketing redis fields collided: %q", apiKey)
	}
}

func TestEnsureApiEngineSMSAuditTargetNilTrustfinPool(t *testing.T) {
	prev := database.DBTrustfinMarketing
	database.DBTrustfinMarketing = nil
	t.Cleanup(func() { database.DBTrustfinMarketing = prev })

	err := services.EnsureApiEngineSMSAuditTargetForTest("trustfin", "apiengine")
	if err == nil {
		t.Fatal("nil Trustfin Marketing pool must fail closed before send")
	}
	if !strings.Contains(err.Error(), "no api-engine SMS output target") {
		t.Fatalf("unexpected error: %v", err)
	}

	err = services.EnsureApiEngineSMSAuditTargetForTest("wecredit", "marketing")
	if err == nil {
		t.Fatal("non-inventory client must fail closed")
	}
}

func TestEnsureApiEngineSMSAuditTargetLivePool(t *testing.T) {
	prev := database.DBTrustfinMarketing
	database.DBTrustfinMarketing = &gorm.DB{}
	t.Cleanup(func() { database.DBTrustfinMarketing = prev })

	if err := services.EnsureApiEngineSMSAuditTargetForTest(channelHelper.InventoryAPIEngineTrustfin, "apiengine"); err != nil {
		t.Fatalf("live pool must pass: %v", err)
	}
}

func TestValidateApiEngineSMSAuditTargetsQueueWithoutPool(t *testing.T) {
	prevCfg := config.Configs
	prevTF := database.DBTrustfinMarketing
	prevMkt := database.DBMarketing
	t.Cleanup(func() {
		config.Configs = prevCfg
		database.DBTrustfinMarketing = prevTF
		database.DBMarketing = prevMkt
	})

	config.Configs = models.Config{
		AwsApiEngineTrustfinSmsQueueUrl: "https://sqs.example/api-engine-trustfin-sms",
	}
	database.DBTrustfinMarketing = nil
	if err := services.ValidateApiEngineSMSAuditTargets(); err == nil {
		t.Fatal("Trustfin queue without Marketing pool must refuse startup")
	}

	database.DBTrustfinMarketing = &gorm.DB{}
	config.Configs.AwsApiEngineWeCreditSmsQueueUrl = "https://sqs.example/api-engine-wecredit-sms"
	database.DBMarketing = nil
	if err := services.ValidateApiEngineSMSAuditTargets(); err == nil {
		t.Fatal("WeCredit api-engine queue without Marketing pool must refuse startup")
	}

	database.DBMarketing = &gorm.DB{}
	if err := services.ValidateApiEngineSMSAuditTargets(); err != nil {
		t.Fatalf("both pools live must pass: %v", err)
	}
}

func TestQueueLaneRejectsApiEngineSource(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{
		AwsApiEngineTrustfinSmsQueueUrl: "https://sqs.example/api-engine-trustfin-sms",
		AwsApiEngineWeCreditSmsQueueUrl: "https://sqs.example/api-engine-wecredit-sms",
		AwsWeCreditSmsQueueUrl:          "https://sqs.example/wecredit-sms",
	}

	if !services.QueueLaneRejectsApiEngineSource("https://sqs.example/api-engine-trustfin-sms", "marketing") {
		t.Fatal("marketing Source on api-engine Trustfin lane must be rejected")
	}
	if !services.QueueLaneRejectsApiEngineSource("https://sqs.example/api-engine-wecredit-sms", "") {
		t.Fatal("blank Source on api-engine WeCredit lane must be rejected")
	}
	if services.QueueLaneRejectsApiEngineSource("https://sqs.example/api-engine-trustfin-sms", "apiengine") {
		t.Fatal("apiengine Source must be accepted")
	}
	if services.QueueLaneRejectsApiEngineSource("https://sqs.example/wecredit-sms", "marketing") {
		t.Fatal("marketing WeCredit SMS lane must not enforce apiengine Source")
	}
}

func TestQueueLaneRejectsApiEngineNonSMSChannel(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{
		AwsApiEngineTrustfinSmsQueueUrl: "https://sqs.example/api-engine-trustfin-sms",
		AwsApiEngineWeCreditSmsQueueUrl: "https://sqs.example/api-engine-wecredit-sms",
		AwsWeCreditSmsQueueUrl:          "https://sqs.example/wecredit-sms",
	}

	if !services.QueueLaneRejectsApiEnginePayload("https://sqs.example/api-engine-wecredit-sms", "apiengine", "WHATSAPP") {
		t.Fatal("apiengine WhatsApp on SMS-only api-engine lane must be rejected")
	}
	if !services.QueueLaneRejectsApiEnginePayload("https://sqs.example/api-engine-trustfin-sms", "apiengine", "RCS") {
		t.Fatal("apiengine RCS on SMS-only api-engine lane must be rejected")
	}
	if services.QueueLaneRejectsApiEnginePayload("https://sqs.example/api-engine-trustfin-sms", "apiengine", "SMS") {
		t.Fatal("apiengine SMS must be accepted")
	}
	if services.QueueLaneRejectsApiEnginePayload("https://sqs.example/wecredit-sms", "apiengine", "WHATSAPP") {
		t.Fatal("marketing WeCredit SMS lane must not enforce api-engine channel")
	}
}

func TestApiEngineAssignVendorRejectResult(t *testing.T) {
	got := services.ApiEngineAssignVendorRejectResultForTest(
		sdkModels.CommApiRequestBody{Vendor: "PINNACLE"},
		"requested vendor is not active",
	)
	if got.Accepted || !got.AckSQS {
		t.Fatalf("reject must be terminal failed: %#v", got)
	}
	if got.ResolvedVendor != "PINNACLE" {
		t.Fatalf("vendor = %q", got.ResolvedVendor)
	}
	if got.DBData["ResponseMessage"] != "requested vendor is not active" {
		t.Fatalf("response = %#v", got.DBData["ResponseMessage"])
	}
}

func TestEnrichApiEngineReplayResultFillsVendorAndAccount(t *testing.T) {
	cache.InitializeCache()
	c := cache.GetCache()
	rows := []cache.VendorAccountRow{{
		Id: 1, Client: channelHelper.InventoryAPIEngineTrustfin, Channel: "SMS", Vendor: "PINNACLE",
		AccountName: "cleartrust", Priority: 1, IsActive: 1, HealthStatus: "healthy",
		ApiUrl: "https://transapi.example/genericapi/JSONGenericReceiver", ApiKey: "secret", SenderId: "TRUSFN",
	}}
	if !c.Set(cache.VendorAccountsData, rows) {
		t.Fatal("failed to set vendor accounts")
	}
	c.Wait()

	data := sdkModels.CommApiRequestBody{
		Client: channelHelper.InventoryAPIEngineTrustfin, Source: "apiengine", Channel: "SMS",
		Vendor: "PINNACLE",
	}
	replay := services.EnrichApiEngineReplayResultForTest(data, sms.TerminalReplayResult(data, "txn-1", ""))
	if replay.ResolvedVendor != "PINNACLE" {
		t.Fatalf("ResolvedVendor=%q", replay.ResolvedVendor)
	}
	if replay.AccountName != "cleartrust" || replay.SenderId != "TRUSFN" {
		t.Fatalf("account overlay missing: account=%q sender=%q", replay.AccountName, replay.SenderId)
	}
}
