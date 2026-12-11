package consumerServices_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	services "github.com/wecredit/communication-sdk/internal/services/consumerServices"
	"github.com/wecredit/communication-sdk/sdk/models"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/variables"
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
	data = sdkModels.CommApiRequestBody{Client: channelHelper.InventoryAPIEngineTrustfin, Source: "apiengine"}
	services.StampApiEngineInventoryClientForTest(&data)
	if data.Client != channelHelper.InventoryAPIEngineTrustfin {
		t.Fatalf("inventory identity must stay %q", data.Client)
	}
	data = sdkModels.CommApiRequestBody{Client: "trustfin", Source: "marketing"}
	services.StampApiEngineInventoryClientForTest(&data)
	if data.Client != "trustfin" {
		t.Fatalf("non-apiengine must not stamp, got %q", data.Client)
	}
}

func TestApiEngineSmsOutputTarget(t *testing.T) {
	_, table := services.ApiEngineSmsOutputTargetForTest(channelHelper.InventoryAPIEngineWeCredit)
	if table != variables.ApiEngineWeCreditSMSOutputTable {
		t.Fatalf("wecredit table=%q", table)
	}
	_, table = services.ApiEngineSmsOutputTargetForTest(channelHelper.InventoryAPIEngineTrustfin)
	if table != variables.ApiEngineTrustfinSMSOutputTable {
		t.Fatalf("trustfin table=%q", table)
	}
	db, table := services.ApiEngineSmsOutputTargetForTest("wecredit")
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
		EventId: "apiengine-sms-ivr-1",
	}
	if !services.IsApiEngineSMSDispatch(data) {
		t.Fatal("expected apiengine dispatch")
	}
	key := channelHelper.GenerateRedisKeyForRequest(data)
	if key != "apiengine-sms-ivr-1" {
		t.Fatalf("EventId redis key = %q", key)
	}
	marketing := sdkModels.CommApiRequestBody{
		Client: "wecredit", Channel: "SMS", Source: "marketing", SourceRowId: 9, EventId: "marketing-9",
	}
	mKey := channelHelper.GenerateRedisKeyForRequest(marketing)
	if mKey == key {
		t.Fatal("apiengine EventId must not collide with marketing redis field")
	}
}
