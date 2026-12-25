package channelHelper_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

func TestPopulateSmsFieldsConvertsTemplateEntityID(t *testing.T) {
	request := extapimodels.SmsRequestBody{}
	channelHelper.PopulateSmsFields(&request, map[string]interface{}{
		"TemplateEntityId": int64(1001234567890123456),
		"TemplateHeader":   "WECRPL",
	})

	if request.TemplateEntityId != "1001234567890123456" {
		t.Fatalf("TemplateEntityId = %q", request.TemplateEntityId)
	}
	if request.TemplateHeader != "WECRPL" {
		t.Fatalf("TemplateHeader = %q", request.TemplateHeader)
	}
}

func TestPopulateSmsFieldsFillsPaymentLinkFromTemplateLinkMobile(t *testing.T) {
	request := extapimodels.SmsRequestBody{Mobile: "9876543210"}
	channelHelper.PopulateSmsFields(&request, map[string]interface{}{
		"Link": "https://loanapply.jetfund.in/auth?partner_id=Trustfin&utm_medium=SMS&utm_campaign=<mobile>_RJ",
	})
	want := "https://loanapply.jetfund.in/auth?partner_id=Trustfin&utm_medium=SMS&utm_campaign=9876543210_RJ"
	if request.PaymentLink != want {
		t.Fatalf("PaymentLink = %q, want %q", request.PaymentLink, want)
	}

	request.PaymentLink = "https://wecredit.co.in/pre_auth=token"
	channelHelper.PopulateSmsFields(&request, map[string]interface{}{
		"Link": "https://loanapply.jetfund.in/auth?partner_id=Trustfin&utm_medium=SMS&utm_campaign=<mobile>_RJ",
	})
	if request.PaymentLink != "https://wecredit.co.in/pre_auth=token" {
		t.Fatalf("payload PaymentLink should win, got %q", request.PaymentLink)
	}
}

func TestFetchTemplateDataByReference(t *testing.T) {
	msg := sdkModels.CommApiRequestBody{
		ProcessName:       "fatakpay",
		Client:            "wecredit",
		Channel:           "SMS",
		Vendor:            "SINCH",
		TemplateReference: "1707177200722881790",
	}
	templates := map[string]map[string]interface{}{
		"Process:fatakpay|Stage:1.01|Client:wecredit|Channel:SMS|Vendor:SINCH": {
			"IsActive":      variables.Active,
			"DltTemplateId": int64(1707177200722881790),
			"TemplateName":  "FATAKPAY_1",
			"Client":        "wecredit",
			"Channel":       "SMS",
			"Vendor":        "SINCH",
			"Process":       "fatakpay",
			"TemplateText":  "hello {#var#}",
		},
	}

	data, vendor, err := channelHelper.FetchTemplateDataByReference(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if vendor != "SINCH" {
		t.Fatalf("vendor = %q, want SINCH", vendor)
	}
	if data["TemplateText"] != "hello {#var#}" {
		t.Fatalf("TemplateText = %v", data["TemplateText"])
	}
}

func TestFetchTemplateDataByReferenceRequiresProcess(t *testing.T) {
	msg := sdkModels.CommApiRequestBody{
		Client: "wecredit", Channel: "SMS", Vendor: "PINNACLE", TemplateReference: "1777178764367201169",
	}

	_, _, err := channelHelper.FetchTemplateDataByReference(msg, map[string]map[string]interface{}{})
	if err == nil || !strings.Contains(err.Error(), "process name is required") {
		t.Fatalf("error = %v, want missing-process validation", err)
	}
}

func TestFetchTemplateDataByReferenceSeparatesProcesses(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"branch": {
			"IsActive": variables.Active, "DltTemplateId": int64(1777178764367201169),
			"Client": "wecredit", "Channel": "SMS", "Vendor": "PINNACLE", "Process": "Branch", "TemplateText": "production",
		},
		"branch-test": {
			"IsActive": variables.Active, "DltTemplateId": int64(1777178764367201169),
			"Client": "wecredit", "Channel": "SMS", "Vendor": "PINNACLE", "Process": "Branch_test", "TemplateText": "test",
		},
	}
	msg := sdkModels.CommApiRequestBody{
		ProcessName: "Branch_test", Client: "wecredit", Channel: "SMS", Vendor: "PINNACLE",
		TemplateReference: "1777178764367201169",
	}

	data, _, err := channelHelper.FetchTemplateDataByReference(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if data["TemplateText"] != "test" {
		t.Fatalf("TemplateText = %v, want test process template", data["TemplateText"])
	}
}

func TestResolveTemplateDataUsesReferenceWhenPresent(t *testing.T) {
	msg := sdkModels.CommApiRequestBody{
		ProcessName:       "fatakpay",
		Stage:             9.99,
		Client:            "wecredit",
		Channel:           "SMS",
		Vendor:            "SINCH",
		TemplateReference: "1707177200722881790",
	}
	templates := map[string]map[string]interface{}{
		"Process:fatakpay|Stage:1.01|Client:wecredit|Channel:SMS|Vendor:SINCH": {
			"IsActive":      variables.Active,
			"DltTemplateId": int64(1707177200722881790),
			"TemplateName":  "FATAKPAY_1",
			"Client":        "wecredit",
			"Channel":       "SMS",
			"Vendor":        "SINCH",
			"Process":       "fatakpay",
			"TemplateText":  "referenced",
		},
	}

	data, _, err := channelHelper.ResolveTemplateData(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if data["TemplateText"] != "referenced" {
		t.Fatalf("TemplateText = %v", data["TemplateText"])
	}
}

func TestFetchTemplateDataByReferenceUsesTemplateNameForRCS(t *testing.T) {
	msg := sdkModels.CommApiRequestBody{
		ProcessName:       "zapcash",
		Client:            "zapcash",
		Channel:           "RCS",
		Vendor:            "PINNACLE",
		TemplateReference: "TPL_RCS_1",
	}
	templates := map[string]map[string]interface{}{
		"Process:zapcash|Stage:9.01|Client:zapcash|Channel:RCS|Vendor:PINNACLE": {
			"IsActive":      variables.Active,
			"DltTemplateId": int64(1707177200722881790),
			"TemplateName":  "TPL_RCS_1",
			"Client":        "zapcash",
			"Channel":       "RCS",
			"Vendor":        "PINNACLE",
			"Process":       "zapcash",
			"TemplateText":  "rcs template",
		},
	}

	data, vendor, err := channelHelper.FetchTemplateDataByReference(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if vendor != "PINNACLE" {
		t.Fatalf("vendor = %q, want PINNACLE", vendor)
	}
	if data["TemplateName"] != "TPL_RCS_1" {
		t.Fatalf("TemplateName = %v", data["TemplateName"])
	}
}

func TestFetchTemplateDataDoesNotCrossVendorWhenVendorExplicit(t *testing.T) {
	msg := sdkModels.CommApiRequestBody{
		ProcessName: "nurture",
		Stage:       1.01,
		Client:      "wecredit",
		Channel:     "SMS",
		Vendor:      "PINNACLE",
	}
	templates := map[string]map[string]interface{}{
		"Process:NURTURE|Stage:1.01|Client:wecredit|Channel:SMS|Vendor:SINCH": {
			"IsActive":     variables.Active,
			"TemplateText": "hello",
		},
	}

	_, vendor, err := channelHelper.FetchTemplateData(msg, templates)
	if err == nil {
		t.Fatal("expected error when explicit vendor template is missing")
	}
	if vendor != "PINNACLE" {
		t.Fatalf("vendor = %q, want PINNACLE", vendor)
	}
	if !strings.Contains(err.Error(), "PINNACLE") {
		t.Fatalf("error should mention explicit vendor, got %v", err)
	}
}

func TestFetchTemplateDataSelectsLowestIDForMultiActiveStage(t *testing.T) {
	msg := sdkModels.CommApiRequestBody{ProcessName: "P", Stage: 1, Client: "wecredit", Channel: "SMS", Vendor: "SINCH"}
	base := map[string]interface{}{"IsActive": variables.Active, "Client": "wecredit", "Channel": "SMS", "Vendor": "SINCH", "Process": "P"}
	first := map[string]interface{}{"Id": int64(1), "TemplateName": "first"}
	for key, value := range base {
		first[key] = value
	}
	second := map[string]interface{}{"Id": int64(2), "TemplateName": "second"}
	for key, value := range base {
		second[key] = value
	}
	templates := map[string]map[string]interface{}{
		"Process:P|Stage:1.00|Client:wecredit|Channel:SMS|Vendor:SINCH|Id:2": second,
		"Process:P|Stage:1.00|Client:wecredit|Channel:SMS|Vendor:SINCH|Id:1": first,
	}
	data, _, err := channelHelper.FetchTemplateData(msg, templates)
	if err != nil {
		t.Fatalf("FetchTemplateData() error = %v", err)
	}
	if data["TemplateName"] != "first" {
		t.Fatalf("selected %v, want lowest-ID template", data["TemplateName"])
	}
}

func TestFetchTemplateDataDoesNotMatchVendorPrefix(t *testing.T) {
	msg := sdkModels.CommApiRequestBody{ProcessName: "P", Stage: 1, Client: "wecredit", Channel: "SMS", Vendor: "SINCH"}
	key := "Process:P|Stage:1.00|Client:wecredit|Channel:SMS|Vendor:SINCH2"
	templates := map[string]map[string]interface{}{
		key: {"IsActive": variables.Active, "Vendor": "SINCH2", "TemplateText": "wrong vendor"},
	}
	if _, _, err := channelHelper.FetchTemplateData(msg, templates); err == nil {
		t.Fatal("expected no template for SINCH when only SINCH2 is active")
	}
}

func TestFetchTemplateDataSameVendorStageFallback(t *testing.T) {
	msg := sdkModels.CommApiRequestBody{
		ProcessName: "nurture",
		Stage:       1.01,
		Client:      "wecredit",
		Channel:     "SMS",
		Vendor:      "PINNACLE",
	}
	templates := map[string]map[string]interface{}{
		"Process:NURTURE|Stage:1.02|Client:wecredit|Channel:SMS|Vendor:PINNACLE": {
			"IsActive":     variables.Active,
			"TemplateText": "fallback",
		},
	}

	data, vendor, err := channelHelper.FetchTemplateData(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if vendor != "PINNACLE" {
		t.Fatalf("vendor = %q, want PINNACLE", vendor)
	}
	if data["TemplateText"] != "fallback" {
		t.Fatalf("TemplateText = %v", data["TemplateText"])
	}
}

func TestFetchTemplateDataProcessCaseInsensitive(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"Process:TRUSTFIN_JETFUND|Stage:0.00|Client:api-engine-trustfin|Channel:SMS|Vendor:PINNACLE": {
			"IsActive":     variables.Active,
			"TemplateText": "jetfund sms",
		},
	}
	for _, process := range []string{"trustfin_jetfund", "TRUSTFIN_JETFUND", "Trustfin_Jetfund"} {
		msg := sdkModels.CommApiRequestBody{
			ProcessName: process,
			Stage:       0,
			Client:      "api-engine-trustfin",
			Channel:     "SMS",
			Vendor:      "PINNACLE",
		}
		data, vendor, err := channelHelper.FetchTemplateData(msg, templates)
		if err != nil {
			t.Fatalf("ProcessName=%q: unexpected error: %v", process, err)
		}
		if vendor != "PINNACLE" {
			t.Fatalf("ProcessName=%q: vendor = %q", process, vendor)
		}
		if data["TemplateText"] != "jetfund sms" {
			t.Fatalf("ProcessName=%q: TemplateText = %v", process, data["TemplateText"])
		}
	}
}

func TestFetchTemplateDataApiEngineMatchesNullStageTemplate(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"Process:TRUSTFIN_LENDINGPLATE|Stage:|Client:api-engine-trustfin|Channel:SMS|Vendor:PINNACLE": {
			"IsActive":     variables.Active,
			"TemplateText": "lendingplate sms",
		},
	}
	msg := sdkModels.CommApiRequestBody{
		ProcessName: "TRUSTFIN_LENDINGPLATE",
		Source:      "apiengine",
		Client:      "api-engine-trustfin",
		Channel:     "SMS",
		Vendor:      "PINNACLE",
	}

	data, vendor, err := channelHelper.FetchTemplateData(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if vendor != "PINNACLE" {
		t.Fatalf("vendor = %q, want PINNACLE", vendor)
	}
	if data["TemplateText"] != "lendingplate sms" {
		t.Fatalf("TemplateText = %v", data["TemplateText"])
	}
}

func TestFetchTemplateDataApiEnginePrefersStageZeroOverNullStage(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"Process:TRUSTFIN_JETFUND|Stage:0.00|Client:api-engine-trustfin|Channel:SMS|Vendor:PINNACLE": {
			"IsActive":     variables.Active,
			"TemplateText": "stage zero",
		},
		"Process:TRUSTFIN_JETFUND|Stage:|Client:api-engine-trustfin|Channel:SMS|Vendor:PINNACLE": {
			"IsActive":     variables.Active,
			"TemplateText": "null stage",
		},
	}
	msg := sdkModels.CommApiRequestBody{
		ProcessName: "trustfin_jetfund",
		Source:      "apiengine",
		Client:      "api-engine-trustfin",
		Channel:     "SMS",
		Vendor:      "PINNACLE",
	}

	data, _, err := channelHelper.FetchTemplateData(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if data["TemplateText"] != "stage zero" {
		t.Fatalf("TemplateText = %v, want stage zero", data["TemplateText"])
	}
}

func TestFetchTemplateDataNullStageOnlyForApiEngine(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"Process:BRANCH|Stage:|Client:wecredit|Channel:SMS|Vendor:PINNACLE": {
			"IsActive":     variables.Active,
			"TemplateText": "marketing",
		},
	}
	msg := sdkModels.CommApiRequestBody{
		ProcessName: "Branch",
		Client:      "wecredit",
		Channel:     "SMS",
		Vendor:      "PINNACLE",
	}

	if _, _, err := channelHelper.FetchTemplateData(msg, templates); err == nil {
		t.Fatal("expected no template for a non-api-engine stage-0 send against a NULL-stage row")
	}
}

func TestFetchTemplateDataByReferenceMatchesByTemplateName(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"a": {
			"IsActive": variables.Active, "TemplateName": "tpl_wa",
			"Client": "wecredit", "Channel": "WHATSAPP", "Vendor": "SINCH",
			"Process": "camp_a", "AppId": "app-a",
		},
		"b": {
			"IsActive": variables.Active, "TemplateName": "tpl_wa_other",
			"Client": "wecredit", "Channel": "WHATSAPP", "Vendor": "SINCH",
			"Process": "camp_a", "AppId": "app-b",
		},
	}
	msg := sdkModels.CommApiRequestBody{
		ProcessName: "camp_a", Client: "wecredit", Channel: "WHATSAPP", Vendor: "SINCH",
		TemplateReference: "tpl_wa",
	}
	data, _, err := channelHelper.FetchTemplateDataByReference(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if data["AppId"] != "app-a" {
		t.Fatalf("AppId = %v, want app-a", data["AppId"])
	}
}

func TestFetchTemplateDataByReferenceDisambiguatesWhatsappAppId(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"a": {
			"IsActive": variables.Active, "TemplateName": "tpl_wa",
			"Client": "wecredit", "Channel": "WHATSAPP", "Vendor": "PINNACLE",
			"Process": "camp_a", "AppId": "app-a", "TemplateText": "via-a",
		},
		"b": {
			"IsActive": variables.Active, "TemplateName": "tpl_wa",
			"Client": "wecredit", "Channel": "WHATSAPP", "Vendor": "PINNACLE",
			"Process": "camp_a", "AppId": "app-b", "TemplateText": "via-b",
		},
	}
	msg := sdkModels.CommApiRequestBody{
		ProcessName: "camp_a", Client: "wecredit", Channel: "WHATSAPP", Vendor: "PINNACLE",
		TemplateReference: "tpl_wa", AppId: "app-b",
	}
	data, _, err := channelHelper.FetchTemplateDataByReference(msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if data["TemplateText"] != "via-b" {
		t.Fatalf("TemplateText = %v, want via-b", data["TemplateText"])
	}

	msg.AppId = ""
	_, _, err = channelHelper.FetchTemplateDataByReference(msg, templates)
	if err == nil || !strings.Contains(err.Error(), "multiple active templates") {
		t.Fatalf("error = %v, want multiple-active without AppId", err)
	}
}

func TestFetchTemplateDataByReferenceAllowsSameWhatsappAppId(t *testing.T) {
	base := map[string]interface{}{
		"IsActive": variables.Active, "TemplateName": "tpl_wa",
		"Client": "wecredit", "Channel": "WHATSAPP", "Vendor": "PINNACLE", "Process": "camp_a",
		"AppId": "same-app",
	}
	first := make(map[string]interface{}, len(base)+2)
	for key, value := range base {
		first[key] = value
	}
	first["Id"], first["TemplateText"] = int64(2), "first"
	second := make(map[string]interface{}, len(base)+2)
	for key, value := range base {
		second[key] = value
	}
	second["Id"], second["TemplateText"] = int64(10), "second"

	msg := sdkModels.CommApiRequestBody{
		ProcessName: "camp_a", Client: "wecredit", Channel: "WHATSAPP", Vendor: "PINNACLE", TemplateReference: "tpl_wa",
	}
	data, _, err := channelHelper.FetchTemplateDataByReference(msg, map[string]map[string]interface{}{"Id:10": second, "Id:2": first})
	if err != nil {
		t.Fatalf("same-AppId duplicates should resolve: %v", err)
	}
	if data["TemplateText"] != "first" {
		t.Fatalf("selected %v, want lowest-ID template", data["TemplateText"])
	}
}

func marketingRRMsg(templateName, appID string) sdkModels.CommApiRequestBody {
	return sdkModels.CommApiRequestBody{
		ProcessName:                  "TRUSTPAISA_UTILITY",
		Client:                       "wecredit",
		Channel:                      "WHATSAPP",
		Vendor:                       "TIMES",
		TemplateReference:            templateName,
		AppId:                        appID,
		Source:                       "marketing",
		TrustPayloadWhatsappIdentity: true,
	}
}

func waTemplate(id int64, name, appID, vars string) map[string]interface{} {
	return map[string]interface{}{
		"Id":                id,
		"IsActive":          variables.Active,
		"TemplateName":      name,
		"Client":            "wecredit",
		"Channel":           "WHATSAPP",
		"Vendor":            "TIMES",
		"Process":           "TRUSTPAISA_UTILITY",
		"AppId":             appID,
		"TemplateVariables": vars,
	}
}

func waTemplateInactive(id int64, name, appID, vars string) map[string]interface{} {
	row := waTemplate(id, name, appID, vars)
	row["IsActive"] = variables.Inactive
	return row
}

func TestReallocateInactiveMarketingWhatsappRRPicksLowestCompatibleID(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"later": waTemplate(20, "w3_trustpaisa_utility_21_02", "app-w3", ""),
		"first": waTemplate(11, "w3_trustpaisa_utility_21_03", "app-w3", ""),
		"other": waTemplate(5, "w5_trustpaisa_utility_21_01", "app-w5", ""),
		"named": waTemplateInactive(9, "w3_trustpaisa_utility_15_july_01", "app-w3", ""),
	}
	msg := marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")

	data, vendor, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if vendor != "TIMES" {
		t.Fatalf("vendor = %q", vendor)
	}
	if data["TemplateName"] != "w3_trustpaisa_utility_21_03" {
		t.Fatalf("TemplateName = %v, want lowest compatible Id", data["TemplateName"])
	}
	if msg.TemplateReference != "w3_trustpaisa_utility_21_03" || msg.AppId != "app-w3" || msg.Vendor != "TIMES" {
		t.Fatalf("msg identity = %s/%s/%s", msg.TemplateReference, msg.AppId, msg.Vendor)
	}
}

func TestReallocateInactiveMarketingWhatsappRRRejectsNamedCampaign(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"live": waTemplate(11, "w3_trustpaisa_utility_21_03", "app-w3", ""),
	}
	msg := marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")
	msg.TrustPayloadWhatsappIdentity = false

	_, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates)
	if err == nil {
		t.Fatal("named campaign templates must stay fail-closed")
	}
	if msg.TemplateReference != "w3_trustpaisa_utility_15_july_01" {
		t.Fatalf("named reference mutated to %s", msg.TemplateReference)
	}
}

func TestReallocateInactiveMarketingWhatsappRRFailsWhenAppIdCatalogEmpty(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"named":      waTemplateInactive(9, "w3_trustpaisa_utility_15_july_01", "app-w3", ""),
		"other-waba": waTemplate(5, "w5_trustpaisa_utility_21_01", "app-w5", ""),
	}
	msg := marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")

	_, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates)
	if err == nil || !strings.Contains(err.Error(), "no active whatsapp templates") {
		t.Fatalf("error = %v, want fail-closed empty AppId catalog", err)
	}
}

func TestReallocateInactiveMarketingWhatsappRRRequiresMatchingLink(t *testing.T) {
	named := waTemplateInactive(9, "w3_trustpaisa_utility_15_july_01", "app-w3", "")
	named["Link"] = "https://a.example/day1"
	wrongLink := waTemplate(11, "w3_trustpaisa_utility_21_03", "app-w3", "")
	wrongLink["Link"] = "https://a.example/day2"
	match := waTemplate(12, "w3_trustpaisa_utility_21_05", "app-w3", "")
	match["Link"] = "https://a.example/day1"
	templates := map[string]map[string]interface{}{
		"named":     named,
		"wrongLink": wrongLink,
		"match":     match,
	}
	msg := marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")

	data, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if data["TemplateName"] != "w3_trustpaisa_utility_21_05" {
		t.Fatalf("TemplateName = %v, want matching Link replacement", data["TemplateName"])
	}

	delete(templates, "match")
	msg = marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")
	if _, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates); err == nil {
		t.Fatal("different Link must fail closed")
	}
}

func TestReallocateInactiveMarketingWhatsappRRRequiresExactTemplateVariables(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"named":     waTemplateInactive(9, "w3_trustpaisa_utility_15_july_01", "app-w3", "CustomerName,DueDate"),
		"mismatch":  waTemplate(11, "w3_trustpaisa_utility_21_03", "app-w3", "CustomerName"),
		"reordered": waTemplate(13, "w3_trustpaisa_utility_21_04", "app-w3", "DueDate,CustomerName"),
		"match":     waTemplate(12, "w3_trustpaisa_utility_21_05", "app-w3", "CustomerName,DueDate"),
	}
	msg := marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")
	// Empty positional values still use named TemplateVariables downstream.

	data, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if data["TemplateName"] != "w3_trustpaisa_utility_21_05" {
		t.Fatalf("TemplateName = %v, want exact TemplateVariables match", data["TemplateName"])
	}
}

func TestReallocateInactiveMarketingWhatsappRRRejectsEmptyVendorOrAppId(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"named": waTemplateInactive(9, "w3_trustpaisa_utility_15_july_01", "app-w3", ""),
		"live":  waTemplate(11, "w3_trustpaisa_utility_21_03", "app-w3", ""),
	}

	msg := marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")
	msg.Vendor = ""
	if _, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates); err == nil {
		t.Fatal("empty vendor must fail closed")
	}

	msg = marketingRRMsg("w3_trustpaisa_utility_15_july_01", "")
	if _, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates); err == nil {
		t.Fatal("empty appId must fail closed")
	}
}

func TestIsMissingWhatsappTemplateReferenceIgnoresAmbiguity(t *testing.T) {
	if !channelHelper.IsMissingWhatsappTemplateReference(errors.New("no template found for reference: tpl")) {
		t.Fatal("missing-reference errors should trigger reallocation")
	}
	if channelHelper.IsMissingWhatsappTemplateReference(errors.New("multiple active templates found for reference: tpl")) {
		t.Fatal("ambiguity errors must stay fail-closed")
	}
}

func TestReallocateInactiveMarketingWhatsappRRFailsClosedOnAmbiguousOriginal(t *testing.T) {
	first := waTemplateInactive(9, "w3_trustpaisa_utility_15_july_01", "app-w3", "")
	first["Link"] = "https://a.example/day1"
	second := waTemplateInactive(10, "w3_trustpaisa_utility_15_july_01", "app-w3", "")
	second["Link"] = "https://a.example/day2"
	live := waTemplate(11, "w3_trustpaisa_utility_21_03", "app-w3", "")
	live["Link"] = "https://a.example/day1"
	templates := map[string]map[string]interface{}{
		"first":  first,
		"second": second,
		"live":   live,
	}
	msg := marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")

	_, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates)
	if err == nil || !strings.Contains(err.Error(), "ambiguous original whatsapp template identity") {
		t.Fatalf("error = %v, want fail-closed ambiguous original", err)
	}
}

func TestReallocateInactiveMarketingWhatsappRRRejectsCsvFallbackSource(t *testing.T) {
	templates := map[string]map[string]interface{}{
		"named": waTemplateInactive(9, "w3_trustpaisa_utility_15_july_01", "app-w3", ""),
		"live":  waTemplate(11, "w3_trustpaisa_utility_21_03", "app-w3", ""),
	}
	msg := marketingRRMsg("w3_trustpaisa_utility_15_july_01", "app-w3")
	msg.Source = "csvfallback"

	_, _, err := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templates)
	if err == nil {
		t.Fatal("csvfallback must not use marketing RR reallocation")
	}
}
