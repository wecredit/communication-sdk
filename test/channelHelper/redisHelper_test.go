package channelHelper_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func TestGenerateRedisKeyForRequestUsesEventId(t *testing.T) {
	key := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:            "7014850582",
		Channel:           "SMS",
		Stage:             0,
		CommId:            "", // CommId generated later as WC-...
		EventId:           "marketing-10",
		ProcessName:       "fatakpay",
		TemplateReference: "1707177200722881790",
	})
	if key != "marketing-10_SMS" {
		t.Fatalf("got %q, want marketing-10_SMS", key)
	}

	other := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:            "7014850582",
		Channel:           "SMS",
		Stage:             0,
		EventId:           "marketing-9",
		ProcessName:       "truebalance",
		TemplateReference: "1707177234912222297",
	})
	if other != "marketing-9_SMS" {
		t.Fatalf("got %q, want marketing-9_SMS", other)
	}
	if key == other {
		t.Fatal("distinct marketing rows must not share a Redis key")
	}
}

func TestGenerateRedisKeyForRequestSeparatesMarketingChannelsWithSameId(t *testing.T) {
	sms := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:      "7086813018",
		Channel:     "SMS",
		EventId:     "marketing-63370552",
		ProcessName: "CREDITT",
	})
	whatsapp := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:      "9000000000",
		Channel:     "whatsapp",
		EventId:     "marketing-63370552",
		ProcessName: "FLOT_UTILITY",
	})
	if sms != "marketing-63370552_SMS" {
		t.Fatalf("SMS key = %q, want marketing-63370552_SMS", sms)
	}
	if whatsapp != "marketing-63370552_WHATSAPP" {
		t.Fatalf("WhatsApp key = %q, want marketing-63370552_WHATSAPP", whatsapp)
	}
}

func TestGenerateRedisKeyForRequestKeepsNonMarketingEventId(t *testing.T) {
	for _, eventID := range []string{"query-campaign-7", "4f9a0c1e2b"} {
		key := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
			Mobile:  "7014850582",
			Channel: "WHATSAPP",
			EventId: eventID,
		})
		if key != eventID {
			t.Fatalf("got %q, want %q", key, eventID)
		}
	}
}

func TestGenerateRedisKeyForRequestIgnoresCommId(t *testing.T) {
	key := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:  "7014850582",
		Channel: "SMS",
		Stage:   1.02,
		CommId:  "WC-WECREDIT-already-set",
	})
	want := "7014850582_SMS_1"
	if key != want {
		t.Fatalf("got %q, want %q (CommId must not drive Redis key)", key, want)
	}
}

func TestGenerateRedisKeyForRequestTemplateReferenceWithoutEventId(t *testing.T) {
	key := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:            "7014850582",
		Channel:           "sms",
		Stage:             0,
		ProcessName:       "fatakpay",
		TemplateReference: "TPL_A",
	})
	want := "7014850582_SMS_fatakpay_tpl_a"
	if key != want {
		t.Fatalf("got %q, want %q", key, want)
	}
}

func TestGenerateRedisKeyForRequestLegacyStage(t *testing.T) {
	key := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:  "7014850582",
		Channel: "SMS",
		Stage:   1.02,
		Client:  "creditsea",
	})
	want := "7014850582_SMS_1"
	if key != want {
		t.Fatalf("got %q, want %q", key, want)
	}
}

func TestIsMarketingCampaignRequest(t *testing.T) {
	if !channelHelper.IsMarketingCampaignRequest(sdkModels.CommApiRequestBody{EventId: "marketing-10"}) {
		t.Fatal("expected marketing- prefix to match")
	}
	if channelHelper.IsMarketingCampaignRequest(sdkModels.CommApiRequestBody{EventId: ""}) {
		t.Fatal("empty EventId must not match")
	}
}

func TestGenerateMarketingCampaignDedupKey(t *testing.T) {
	base := sdkModels.CommApiRequestBody{
		Mobile:      "7014850582",
		Client:      "wecredit",
		ProcessName: "FatakPay",
		Channel:     "sms",
		Stage:       0,
	}
	if got := channelHelper.GenerateMarketingCampaignDedupKey(base); got != "7014850582_wecredit_fatakpay_SMS" {
		t.Fatalf("got %q, want 7014850582_wecredit_fatakpay_SMS", got)
	}
	withStage := base
	withStage.Stage = 1.02
	if got := channelHelper.GenerateMarketingCampaignDedupKey(withStage); got != "7014850582_wecredit_fatakpay_SMS_1" {
		t.Fatalf("got %q, want 7014850582_wecredit_fatakpay_SMS_1", got)
	}
	otherClient := base
	otherClient.Client = "zapcash"
	if got := channelHelper.GenerateMarketingCampaignDedupKey(otherClient); got == channelHelper.GenerateMarketingCampaignDedupKey(base) {
		t.Fatal("clients must not share a campaign dedup key")
	}

	wa := sdkModels.CommApiRequestBody{
		Mobile:      "7014850582",
		Client:      "wecredit",
		ProcessName: "FatakPay",
		Channel:     "WHATSAPP",
		Stage:       1,
	}
	if got := channelHelper.GenerateMarketingCampaignDedupKey(wa); got != "wecredit_whatsapp_7014850582" {
		t.Fatalf("WeCredit WA key = %q, want wecredit_whatsapp_7014850582", got)
	}
	waOtherProcess := wa
	waOtherProcess.ProcessName = "TrueBalance"
	if channelHelper.GenerateMarketingCampaignDedupKey(waOtherProcess) != channelHelper.GenerateMarketingCampaignDedupKey(wa) {
		t.Fatal("WeCredit WA must share one key across processes until FlushAll")
	}
}
