package timesPayloads_test

import (
	"testing"

	timesSmsPayload "github.com/wecredit/communication-sdk/internal/channels/sms/times/timesPayloads"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	models "github.com/wecredit/communication-sdk/sdk/models"
)

func TestGetTemplatePayloadAccountResolvedNoGlobalSender(t *testing.T) {
	cfg := models.Config{TimesSmsApiSender: "GLOBAL"}
	_, err := timesSmsPayload.GetTemplatePayload(extapimodels.SmsRequestBody{
		Client: "api-engine-trustfin", AccountResolved: true,
		TemplateText: "hello", Mobile: "9876543210", DltTemplateId: 1,
	}, cfg)
	if err == nil {
		t.Fatal("AccountResolved with blank sender must not use TimesSmsApiSender")
	}

	payload, err := timesSmsPayload.GetTemplatePayload(extapimodels.SmsRequestBody{
		Client: "api-engine-trustfin", AccountResolved: true,
		AccountSenderId: "ACCTSND", TemplateText: "hello", Mobile: "9876543210", DltTemplateId: 1,
	}, cfg)
	if err != nil {
		t.Fatalf("account sender: %v", err)
	}
	if payload["sender"] != "ACCTSND" {
		t.Fatalf("sender = %v", payload["sender"])
	}
}
