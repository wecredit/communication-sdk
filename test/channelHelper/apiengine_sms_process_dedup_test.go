package channelHelper_test

import (
	"errors"
	"testing"

	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func TestGenerateApiEngineSMSProcessDedupKey(t *testing.T) {
	got := channelHelper.GenerateApiEngineSMSProcessDedupKey(channelHelper.InventoryAPIEngineTrustfin, " Jetfund ", "7014850582")
	if got != "api-engine-trustfin_sms_jetfund_7014850582" {
		t.Fatalf("key = %q", got)
	}
}

func TestApiEngineSMSProcessDayClaim(t *testing.T) {
	client, stub := newDedupRedis(t)

	first := apiEngineSMSRow("apiengine-sms-jetfund-1", "jetfund", "7014850582")
	if err := channelHelper.ClaimApiEngineSMSProcessDay(client, first); err != nil {
		t.Fatal(err)
	}
	if err := channelHelper.ClaimApiEngineSMSProcessDay(client, first); err != nil {
		t.Fatalf("redelivery of the owning EventId must stay claimed: %v", err)
	}

	second := apiEngineSMSRow("apiengine-sms-jetfund-2", "jetfund", "7014850582")
	if err := channelHelper.ClaimApiEngineSMSProcessDay(client, second); !errors.Is(err, channelHelper.ErrApiEngineSMSAlreadySentForProcess) {
		t.Fatalf("same process same mobile error = %v", err)
	}

	otherProcess := apiEngineSMSRow("apiengine-sms-hfcl-3", "hfcl", "7014850582")
	if err := channelHelper.ClaimApiEngineSMSProcessDay(client, otherProcess); err != nil {
		t.Fatalf("another process must still send: %v", err)
	}

	wecredit := apiEngineSMSRow("apiengine-sms-jetfund-4", "jetfund", "7014850582")
	wecredit.Client = channelHelper.InventoryAPIEngineWeCredit
	if err := channelHelper.ClaimApiEngineSMSProcessDay(client, wecredit); err != nil {
		t.Fatalf("api-engine WeCredit must not share the TrustFin key: %v", err)
	}

	if got, _ := stub.get("api-engine-trustfin_sms_jetfund_7014850582"); got != "apiengine-sms-jetfund-1" {
		t.Fatalf("owner = %q", got)
	}
}

func TestApiEngineSMSProcessDayClaimEmptyProcessAndRedisError(t *testing.T) {
	client, stub := newDedupRedis(t)

	if err := channelHelper.ClaimApiEngineSMSProcessDay(client, apiEngineSMSRow("apiengine-sms-x-1", " ", "7014850582")); !errors.Is(err, channelHelper.ErrApiEngineSMSProcessRequired) {
		t.Fatalf("empty process error = %v", err)
	}
	if n := stub.len(); n != 0 {
		t.Fatalf("empty process wrote %d keys", n)
	}

	stub.fail("api-engine-trustfin_sms_jetfund_7014850582")
	err := channelHelper.ClaimApiEngineSMSProcessDay(client, apiEngineSMSRow("apiengine-sms-jetfund-5", "jetfund", "7014850582"))
	if err == nil || errors.Is(err, channelHelper.ErrApiEngineSMSAlreadySentForProcess) {
		t.Fatalf("redis error = %v, want a retryable claim error", err)
	}
}

func TestApiEngineSMSProcessDayClaimOwnerReadErrorIsRetryable(t *testing.T) {
	client, stub := newDedupRedis(t)
	key := "api-engine-trustfin_sms_jetfund_7014850582"
	stub.set(key, "apiengine-sms-jetfund-1")
	stub.failRead(key)

	err := channelHelper.ClaimApiEngineSMSProcessDay(client, apiEngineSMSRow("apiengine-sms-jetfund-1", "jetfund", "7014850582"))
	if err == nil || errors.Is(err, channelHelper.ErrApiEngineSMSAlreadySentForProcess) {
		t.Fatalf("owner read error = %v, want a retryable claim error", err)
	}
}

func apiEngineSMSRow(eventID, process, mobile string) sdkModels.CommApiRequestBody {
	return sdkModels.CommApiRequestBody{
		EventId:     eventID,
		Client:      channelHelper.InventoryAPIEngineTrustfin,
		Source:      "apiengine",
		Channel:     "SMS",
		ProcessName: process,
		Mobile:      mobile,
	}
}
