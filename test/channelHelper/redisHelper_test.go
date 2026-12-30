package channelHelper_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func TestGenerateRedisKeyForRequestUsesEventId(t *testing.T) {
	key := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:            "7014850582",
		Client:            "wecredit",
		Channel:           "SMS",
		Stage:             0,
		CommId:            "", // CommId generated later as WC-...
		EventId:           "marketing-10",
		ProcessName:       "fatakpay",
		TemplateReference: "1707177200722881790",
	})
	if key != "marketing-10_wecredit_sms" {
		t.Fatalf("got %q, want marketing-10_wecredit_sms", key)
	}

	other := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:            "7014850582",
		Client:            "wecredit",
		Channel:           "SMS",
		Stage:             0,
		EventId:           "marketing-9",
		ProcessName:       "truebalance",
		TemplateReference: "1707177234912222297",
	})
	if other != "marketing-9_wecredit_sms" {
		t.Fatalf("got %q, want marketing-9_wecredit_sms", other)
	}
	if key == other {
		t.Fatal("distinct marketing rows must not share a Redis key")
	}
}

func TestGenerateRedisKeyForRequestSeparatesMarketingChannelsWithSameId(t *testing.T) {
	sms := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:      "7086813018",
		Client:      "wecredit",
		Channel:     "SMS",
		EventId:     "marketing-63370552",
		ProcessName: "CREDITT",
	})
	whatsapp := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Mobile:      "9000000000",
		Client:      "wecredit",
		Channel:     "whatsapp",
		EventId:     "marketing-63370552",
		ProcessName: "FLOT_UTILITY",
	})
	if sms != "marketing-63370552_wecredit_sms" {
		t.Fatalf("SMS key = %q, want marketing-63370552_wecredit_sms", sms)
	}
	if whatsapp != "marketing-63370552_wecredit_whatsapp" {
		t.Fatalf("WhatsApp key = %q, want marketing-63370552_wecredit_whatsapp", whatsapp)
	}
}

func TestGenerateRedisKeyForRequestSeparatesMarketingClientsWithSameId(t *testing.T) {
	wecredit := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Client:  "wecredit",
		Channel: "WHATSAPP",
		EventId: "marketing-100",
	})
	trustfin := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Client:  "trustfin",
		Channel: "WHATSAPP",
		EventId: "marketing-100",
	})
	if wecredit != "marketing-100_wecredit_whatsapp" {
		t.Fatalf("WeCredit key = %q", wecredit)
	}
	if trustfin != "marketing-100_trustfin_whatsapp" {
		t.Fatalf("Trustfin key = %q", trustfin)
	}
	blankClient := channelHelper.GenerateRedisKeyForRequest(sdkModels.CommApiRequestBody{
		Channel: "SMS",
		EventId: "marketing-5",
	})
	if blankClient != "marketing-5_wecredit_sms" {
		t.Fatalf("blank client defaults to wecredit: got %q", blankClient)
	}
}

func TestTrustfinScopedMarketingEventIdStaysMarketingCampaign(t *testing.T) {
	data := sdkModels.CommApiRequestBody{
		Client:  "trustfin",
		Channel: "SMS",
		EventId: "marketing-trustfin_sms_42",
	}
	if !channelHelper.IsMarketingCampaignRequest(data) {
		t.Fatal("scoped Trustfin EventId must keep marketing campaign dedup/policy")
	}
	if key := channelHelper.GenerateRedisKeyForRequest(data); key != "marketing-trustfin_sms_42_trustfin_sms" {
		t.Fatalf("key = %q", key)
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

func TestIsCsvFallbackCampaignRequestAndScopedKey(t *testing.T) {
	data := sdkModels.CommApiRequestBody{
		EventId: "csvfallback/job-a/9",
		Client:  "wecredit",
		Channel: "WHATSAPP",
	}
	if !channelHelper.IsCsvFallbackCampaignRequest(data) {
		t.Fatal("expected csvfallback/ prefix")
	}
	if !channelHelper.IsCampaignDayCapRequest(data) {
		t.Fatal("csvfallback must participate in day-cap")
	}
	got := channelHelper.GenerateRedisKeyForRequest(data)
	want := "csvfallback/job-a/9_wecredit_whatsapp"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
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

func TestGenerateMarketingCampaignDedupKeyZapCashPerLoan(t *testing.T) {
	loan := sdkModels.CommApiRequestBody{
		Mobile:            "7014850582",
		Client:            "zapcash",
		Channel:           "RCS",
		ApplicationNumber: "APP-1",
		Stage:             12.3,
		CampaignDate:      "2026-12-18",
		CollectionSlot:    "Slot-1",
	}
	if got := channelHelper.GenerateMarketingCampaignDedupKey(loan); got != "zapcash_rcs_APP-1_12.30_2026-12-18_slot-1" {
		t.Fatalf("got %q", got)
	}
	otherLoan := loan
	otherLoan.ApplicationNumber = "APP-2"
	if channelHelper.GenerateMarketingCampaignDedupKey(otherLoan) == channelHelper.GenerateMarketingCampaignDedupKey(loan) {
		t.Fatal("two loans on one phone must not share a key")
	}
	noLoan := loan
	noLoan.ApplicationNumber = ""
	if got := channelHelper.GenerateMarketingCampaignDedupKey(noLoan); got != "zapcash_rcs_phone:7014850582_12.30_2026-12-18_slot-1" {
		t.Fatalf("phone fallback got %q", got)
	}
	for _, slot := range []string{"", " ", " Morning "} {
		loan.CollectionSlot = slot
		if got := channelHelper.GenerateMarketingCampaignDedupKey(loan); got != "zapcash_rcs_APP-1_12.30_2026-12-18_morning" {
			t.Fatalf("slot %q generated key %q", slot, got)
		}
	}
}

// Hashes pin nurture GenerateZapCashEventID("zapcash|customer|stage|CHANNEL|date|slot").
func TestZapCashNurtureEventIDMatchesNurtureSlotEventID(t *testing.T) {
	got := channelHelper.ZapCashNurtureEventID(sdkModels.CommApiRequestBody{
		ApplicationNumber: " APP-1 ",
		Stage:             12,
		Channel:           "rcs",
		CampaignDate:      "2026-12-18",
		CollectionSlot:    "Slot-1",
	})
	if got != "af9a2d05bec5e8424052abfb8200fa65d559cf7051e7106008bc983bc8d61cfa" {
		t.Fatalf("application EventId = %s", got)
	}
	got = channelHelper.ZapCashNurtureEventID(sdkModels.CommApiRequestBody{
		Mobile:       "9876543210",
		Stage:        3,
		Channel:      "WHATSAPP",
		CampaignDate: "2026-12-18",
	})
	if got != "cc470abd0d14535ff9fa3cb30657adae1dbbbb5bff9e712f3b78f65977ff937f" {
		t.Fatalf("phone EventId = %s", got)
	}
}
