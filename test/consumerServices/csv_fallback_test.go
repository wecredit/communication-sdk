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
