package pinnaclePayloads_test

import (
	"testing"

	pinnacleSmsPayload "github.com/wecredit/communication-sdk/internal/channels/sms/pinnacle/pinnaclePayloads"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	models "github.com/wecredit/communication-sdk/sdk/models"
)

func TestResolveSenderAccountResolvedNoGlobalFallback(t *testing.T) {
	cfg := models.Config{TimesSmsApiSender: "GLOBAL", PinnacleSmsDltEntityId: "env-entity"}
	_, _, _, err := pinnacleSmsPayload.ResolveSenderMessageEntity(extapimodels.SmsRequestBody{
		Client: "api-engine-trustfin", AccountResolved: true, TemplateText: "hello",
	}, cfg)
	if err == nil {
		t.Fatal("AccountResolved with blank sender must not use TimesSmsApiSender/DefaultSender")
	}

	sender, _, entity, err := pinnacleSmsPayload.ResolveSenderMessageEntity(extapimodels.SmsRequestBody{
		Client: "api-engine-trustfin", AccountResolved: true,
		AccountSenderId: "ACCTSND", AccountDltEntityId: "acct-entity", TemplateText: "hello",
	}, cfg)
	if err != nil {
		t.Fatalf("account fields: %v", err)
	}
	if sender != "ACCTSND" {
		t.Fatalf("sender = %q", sender)
	}
	if entity != "acct-entity" {
		t.Fatalf("entity = %q (must not splice ENV entity)", entity)
	}
}
