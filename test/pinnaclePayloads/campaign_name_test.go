package pinnaclePayloads_test

import (
	"testing"

	pinnacleSmsPayload "github.com/wecredit/communication-sdk/internal/channels/sms/pinnacle/pinnaclePayloads"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
)

func consoleMessageItem(t *testing.T, data extapimodels.SmsRequestBody) map[string]interface{} {
	t.Helper()
	payload, err := pinnacleSmsPayload.BuildConsoleJSONPayload(data, "TRUSTF", "hello", "entity")
	if err != nil {
		t.Fatalf("BuildConsoleJSONPayload: %v", err)
	}
	items, ok := payload["message"].([]map[string]interface{})
	if !ok || len(items) != 1 {
		t.Fatalf("message items = %#v", payload["message"])
	}
	return items[0]
}

func TestConsolePayloadCampaignNameTrustfinMarketingOnly(t *testing.T) {
	base := extapimodels.SmsRequestBody{Mobile: "9876543210", Client: "trustfin", Source: "marketing", Base: " Jet Fund Dec "}
	item := consoleMessageItem(t, base)
	if item["campaignname"] != "Jet Fund Dec" || item["extrares"] != "Jet Fund Dec" {
		t.Fatalf("trustfin item = %#v", item)
	}

	blank := base
	blank.Base = " "
	if _, ok := consoleMessageItem(t, blank)["campaignname"]; ok {
		t.Fatal("blank Base must omit campaignname")
	}

	wecredit := base
	wecredit.Client = "wecredit"
	if _, ok := consoleMessageItem(t, wecredit)["campaignname"]; ok {
		t.Fatal("WeCredit Console payload must not gain campaignname")
	}

	apiEngine := base
	apiEngine.Source = "apiengine"
	if _, ok := consoleMessageItem(t, apiEngine)["campaignname"]; ok {
		t.Fatal("api-engine Trustfin Console payload must not gain campaignname")
	}
}

func TestGenericPayloadNeverCarriesCampaignName(t *testing.T) {
	payload, err := pinnacleSmsPayload.BuildGenericJSONPayload(extapimodels.SmsRequestBody{
		Mobile: "9876543210", Client: "trustfin", Source: "marketing", Base: "Jet Fund Dec",
	}, "key", "TRUSTF", "hello", "entity")
	if err != nil {
		t.Fatalf("BuildGenericJSONPayload: %v", err)
	}
	if _, ok := payload["campaignname"]; ok {
		t.Fatal("generic payload must not carry campaignname")
	}
	if msgs, ok := payload["messages"].([]map[string]interface{}); ok {
		for _, m := range msgs {
			if _, has := m["campaignname"]; has {
				t.Fatal("generic message must not carry campaignname")
			}
		}
	}
}
