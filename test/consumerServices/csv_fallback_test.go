package consumerServices_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/internal/redis"
	services "github.com/wecredit/communication-sdk/internal/services/consumerServices"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func useCsvClaimRedis(t *testing.T) *marketingClaimRedis {
	t.Helper()
	client, stub := newMarketingClaimRedis(t)
	prevRDB := redis.RDB
	prevKey := config.Configs.CommIdempotentKey
	redis.RDB = client
	config.Configs.CommIdempotentKey = "test-csv-claim"
	t.Cleanup(func() {
		redis.RDB = prevRDB
		config.Configs.CommIdempotentKey = prevKey
	})
	return stub
}

func zapCashCsvRow(channel string) sdkModels.CommApiRequestBody {
	return sdkModels.CommApiRequestBody{
		EventId:           "csvfallback/zc-job/run-1/2",
		Source:            "csvfallback",
		SourceRowId:       2,
		Client:            "zapcash",
		Channel:           channel,
		Mobile:            "9876543210",
		ApplicationNumber: "APP-1",
		Stage:             12,
		CampaignDate:      "2026-12-18",
		CollectionSlot:    "slot-1",
	}
}

func receivedMessage(count string) *sqs.Message {
	return &sqs.Message{Attributes: map[string]*string{"ApproximateReceiveCount": aws.String(count)}}
}

func TestZapCashCsvSkipsWhenNurtureAlreadyClaimed(t *testing.T) {
	stub := useCsvClaimRedis(t)
	data := zapCashCsvRow("RCS")
	csvField := channelHelper.GenerateRedisKeyForRequest(data)
	stub.hset(config.Configs.CommIdempotentKey, csvField, "")
	stub.hset(config.Configs.CommIdempotentKey, channelHelper.ZapCashNurtureEventID(data), `{"transactionId":"nurture-txn"}`)

	skip, redisErr, err := services.GateZapCashCsvOnNurtureForTest(data)
	if err != nil {
		t.Fatal(err)
	}
	if !skip || redisErr != channelHelper.ZapCashNurtureDuplicateMessage {
		t.Fatalf("skip=%v redisErr=%q, want nurture duplicate skip", skip, redisErr)
	}
	if !strings.Contains(stub.hget(config.Configs.CommIdempotentKey, csvField), channelHelper.ZapCashNurtureDuplicateMessage) {
		t.Fatal("CSV claim must be sealed with the nurture duplicate message so redelivery replays it")
	}
}

func TestZapCashCsvSendsWhenNurtureHasNotClaimed(t *testing.T) {
	stub := useCsvClaimRedis(t)
	data := zapCashCsvRow("IVR")
	csvField := channelHelper.GenerateRedisKeyForRequest(data)
	stub.hset(config.Configs.CommIdempotentKey, csvField, "")

	skip, redisErr, err := services.GateZapCashCsvOnNurtureForTest(data)
	if err != nil || skip || redisErr != "" {
		t.Fatalf("skip=%v redisErr=%q err=%v, want send", skip, redisErr, err)
	}
	if stub.hget(config.Configs.CommIdempotentKey, csvField) != "" {
		t.Fatal("unclaimed send must keep the blank in-flight CSV claim")
	}
}

func TestWeCreditCsvIgnoresNurtureGate(t *testing.T) {
	useCsvClaimRedis(t)
	data := zapCashCsvRow("SMS")
	data.Client = "wecredit"
	skip, _, err := services.GateZapCashCsvOnNurtureForTest(data)
	if err != nil || skip {
		t.Fatalf("WeCredit CSV skip=%v err=%v, want no nurture gate", skip, err)
	}
}

func TestCsvFallbackForceAckOnlySealedClaimNearDLQ(t *testing.T) {
	stub := useCsvClaimRedis(t)
	data := zapCashCsvRow("RCS")
	csvField := channelHelper.GenerateRedisKeyForRequest(data)

	stub.hset(config.Configs.CommIdempotentKey, csvField, `{"errorMessage":"csv_provider_attempted"}`)
	if services.CsvFallbackForceAckForTest(csvfallback.LaneZapCashRCS, data, receivedMessage("5"), 5) {
		t.Fatal("ambiguous provider attempt must stay on SQS for DLQ reconciliation")
	}

	stub.hset(config.Configs.CommIdempotentKey, csvField, "")
	if services.CsvFallbackForceAckForTest(csvfallback.LaneZapCashRCS, data, receivedMessage("4"), 5) {
		t.Fatal("blank in-flight claim must not be force-acked")
	}

	stub.hset(config.Configs.CommIdempotentKey, csvField, `{"transactionId":"rcs-1"}`)
	if services.CsvFallbackForceAckForTest(csvfallback.LaneZapCashRCS, data, receivedMessage("3"), 5) {
		t.Fatal("sealed claim below maxReceiveCount-1 must stay on SQS for audit retry")
	}
	if !services.CsvFallbackForceAckForTest(csvfallback.LaneZapCashRCS, data, receivedMessage("4"), 5) {
		t.Fatal("sealed claim at maxReceiveCount-1 must be force-acked instead of DLQ'd")
	}
}

func TestTrustfinCsvSMSQueueRejectsOtherChannelAndUnidentifiedRows(t *testing.T) {
	previous := config.Configs.AwsTrustfinCsvSmsQueueUrl
	t.Cleanup(func() { config.Configs.AwsTrustfinCsvSmsQueueUrl = previous })
	const queueURL = "https://sqs.example/trustfin-csv-sms"
	config.Configs.AwsTrustfinCsvSmsQueueUrl = queueURL

	data := zapCashCsvRow("SMS")
	data.Client = "trustfin"
	if services.QueueLaneRejectsCsvFallbackPayload(queueURL, data) {
		t.Fatal("Trustfin SMS CSV must be accepted on its configured lane")
	}
	if !services.QueueLaneRejectsCsvFallbackPayload("https://sqs.example/normal", data) {
		t.Fatal("CSV payload must be rejected on another queue")
	}
	data.Channel = "WHATSAPP"
	if !services.QueueLaneRejectsCsvFallbackPayload(queueURL, data) {
		t.Fatal("same-client channel mismatch must be rejected")
	}
	data.Channel, data.SourceRowId = "SMS", 0
	if !services.QueueLaneRejectsCsvFallbackPayload(queueURL, data) {
		t.Fatal("payload without a CSV line must be rejected")
	}
}

func TestZapCashCsvFirstSlotChecksLegacyMorning(t *testing.T) {
	for _, legacySlot := range []string{"", "morning"} {
		t.Run("nurture slot="+legacySlot, func(t *testing.T) {
			stub := useCsvClaimRedis(t)
			data := zapCashCsvRow("IVR")
			legacy := data
			legacy.CollectionSlot = legacySlot
			stub.hset(config.Configs.CommIdempotentKey, channelHelper.ZapCashNurtureEventID(legacy), `{"transactionId":"legacy-txn"}`)
			skip, reason, err := services.GateZapCashCsvOnNurtureForTest(data)
			if err != nil || !skip || reason != channelHelper.ZapCashNurtureDuplicateMessage {
				t.Fatalf("legacy duplicate skip=%v reason=%q err=%v", skip, reason, err)
			}
			data.CollectionSlot = "slot-2"
			if skip, _, err := services.GateZapCashCsvOnNurtureForTest(data); err != nil || skip {
				t.Fatalf("later slot skip=%v err=%v, want send", skip, err)
			}
		})
	}
}
