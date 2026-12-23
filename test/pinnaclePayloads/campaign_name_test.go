package pinnaclePayloads_test

import (
	"testing"

	pinnacleSmsPayload "github.com/wecredit/communication-sdk/internal/channels/sms/pinnacle/pinnaclePayloads"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
)

func consolePayload(t *testing.T, data extapimodels.SmsRequestBody) (map[string]interface{}, map[string]interface{}) {
	t.Helper()
	payload, err := pinnacleSmsPayload.BuildConsoleJSONPayload(data, "TRUSTF", "hello", "entity")
	if err != nil {
		t.Fatalf("BuildConsoleJSONPayload: %v", err)
	}
	items, ok := payload["message"].([]map[string]interface{})
	if !ok || len(items) != 1 {
		t.Fatalf("message items = %#v", payload["message"])
	}
	return payload, items[0]
}

func TestConsolePayloadCampaignNameTopLevelMarketingOnly(t *testing.T) {
	base := extapimodels.SmsRequestBody{Mobile: "9876543210", Client: "trustfin", Source: "marketing", Base: " Jet Fund Dec "}
	for _, client := range []string{"trustfin", "wecredit"} {
		data := base
		data.Client = client
		payload, item := consolePayload(t, data)
		if payload["campaignname"] != "Jet Fund Dec" || item["extrares"] != "Jet Fund Dec" {
			t.Fatalf("%s payload = %#v", client, payload)
		}
		if _, ok := item["campaignname"]; ok {
			t.Fatalf("%s campaignname must not be per-message", client)
		}
	}

	blank := base
	blank.Base = " "
	if payload, _ := consolePayload(t, blank); payload["campaignname"] != nil {
		t.Fatal("blank Base must omit campaignname")
	}

	apiEngine := base
	apiEngine.Source = "apiengine"
	if payload, _ := consolePayload(t, apiEngine); payload["campaignname"] != nil {
		t.Fatal("api-engine Trustfin Console payload must not gain campaignname")
	}

	apiEngineClient := base
	apiEngineClient.Client = "api-engine-wecredit"
	if payload, _ := consolePayload(t, apiEngineClient); payload["campaignname"] != nil {
		t.Fatal("api-engine WeCredit Console payload must not gain campaignname")
	}
}

func TestGenericPayloadOmitsReportTags(t *testing.T) {
	payload, err := pinnacleSmsPayload.BuildGenericJSONPayload(extapimodels.SmsRequestBody{
		Mobile: "9876543210", Client: "trustfin", Source: "marketing", Base: " Jet Fund Dec ",
	}, "key", "TRUSTF", "hello", "entity")
	if err != nil {
		t.Fatalf("BuildGenericJSONPayload: %v", err)
	}
	if _, ok := payload["campaignname"]; ok {
		t.Fatal("generic payload must omit campaignname")
	}
	msgs, ok := payload["messages"].([]map[string]interface{})
	if !ok || len(msgs) != 1 {
		t.Fatalf("messages = %#v", payload["messages"])
	}
	for _, key := range []string{"campaignname", "msg_tag", "extrares"} {
		if _, ok := msgs[0][key]; ok {
			t.Fatalf("generic item must omit %s: %#v", key, msgs[0])
		}
	}
}
