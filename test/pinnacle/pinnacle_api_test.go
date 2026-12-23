package pinnacleApi_test

import (
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/internal/channels/sms/outcome"
	pinnacleApi "github.com/wecredit/communication-sdk/internal/channels/sms/pinnacle"
	pinnaclepayloads "github.com/wecredit/communication-sdk/internal/channels/sms/pinnacle/pinnaclePayloads"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
)

func TestExtractTransactionIdFromUniqueID(t *testing.T) {
	got := pinnacleApi.ExtractTransactionId(map[string]interface{}{
		"code":   float64(200),
		"status": "success",
		"data": []interface{}{
			map[string]interface{}{
				"mobile":   "917014850582",
				"uniqueid": "60670829786_17877210184629",
			},
		},
	})
	if got != "60670829786_17877210184629" {
		t.Fatalf("transaction id = %q", got)
	}
}

func TestClassifyPinnacleResponseSuccessCode(t *testing.T) {
	status, msg := pinnacleApi.ClassifyPinnacleResponse(map[string]interface{}{
		"code":          float64(200),
		"status":        "success",
		"ApistatusCode": 200,
		"data":          []interface{}{},
	})
	if status != outcome.Submitted {
		t.Fatalf("outcome = %q, want %s", status, outcome.Submitted)
	}
	if !strings.Contains(msg, "bodyCode=200") {
		t.Fatalf("message = %q, want bodyCode=200", msg)
	}
}

func TestClassifyPinnacleResponsePrefersBodyFailureOverHTTPSuccess(t *testing.T) {
	status, _ := pinnacleApi.ClassifyPinnacleResponse(map[string]interface{}{
		"code":          float64(400),
		"status":        "failed",
		"message":       "invalid template",
		"ApistatusCode": 200,
	})
	if status != outcome.FailedFinal {
		t.Fatalf("outcome = %q, want %s", status, outcome.FailedFinal)
	}
}

func TestClassifyPinnacleResponseECStringCode(t *testing.T) {
	status, _ := pinnacleApi.ClassifyPinnacleResponse(map[string]interface{}{
		"code":          "EC1009",
		"status":        "Sorry unable to process request",
		"ApistatusCode": 200,
	})
	if status != outcome.FailedFinal {
		t.Fatalf("outcome = %q, want %s", status, outcome.FailedFinal)
	}
}

func TestClassifyPinnacleResponseFailureCodeBeatsOkSubstring(t *testing.T) {
	status, _ := pinnacleApi.ClassifyPinnacleResponse(map[string]interface{}{
		"code":          float64(401),
		"status":        "failed",
		"message":       "not ok",
		"ApistatusCode": 200,
	})
	if status != outcome.FailedFinal {
		t.Fatalf("outcome = %q, want %s", status, outcome.FailedFinal)
	}
}

func TestResolvePinnacleJSONURL(t *testing.T) {
	cases := map[string]string{
		"https://api.pinnacle.in/index.php/sms/send":  "https://api.pinnacle.in/index.php/sms/json",
		"https://api.pinnacle.in/index.php/sms/json":  "https://api.pinnacle.in/index.php/sms/json",
		"https://api.pinnacle.in/index.php/sms/send/": "https://api.pinnacle.in/index.php/sms/json",
	}
	for in, want := range cases {
		if got := pinnacleApi.ResolvePinnacleJSONURL(in); got != want {
			t.Fatalf("ResolvePinnacleJSONURL(%q)=%q want %q", in, got, want)
		}
	}
}

func TestIsPinnacleGenericURL(t *testing.T) {
	if !pinnacleApi.IsPinnacleGenericURL("https://transapi.pinnacle.in/genericapi/JSONGenericReceiver") {
		t.Fatal("expected generic")
	}
	if pinnacleApi.IsPinnacleGenericURL("https://api.pinnacle.in/index.php/sms/json") {
		t.Fatal("console must not be generic")
	}
}

func TestExtractTransactionIdFromGenericReqID(t *testing.T) {
	got := pinnacleApi.ExtractTransactionId(map[string]interface{}{
		"req_id":   "297362533830197722528000",
		"req_time": "2026-12-11 13:38:30.197",
		"status": map[string]interface{}{
			"reason": "Application Accepted",
			"code":   "200",
			"info":   "ACCEPTED",
		},
	})
	if got != "297362533830197722528000" {
		t.Fatalf("transaction id = %q", got)
	}
}

func TestClassifyPinnacleGenericAccepted(t *testing.T) {
	status, msg := pinnacleApi.ClassifyPinnacleResponse(map[string]interface{}{
		"req_id":        "297362533830197722528000",
		"ApistatusCode": 200,
		"status": map[string]interface{}{
			"reason": "Application Accepted",
			"code":   "200",
			"info":   "ACCEPTED",
		},
	})
	if status != outcome.Submitted {
		t.Fatalf("outcome = %q msg=%s", status, msg)
	}
}

func TestClassifyPinnacleGenericInvalidCredential(t *testing.T) {
	status, _ := pinnacleApi.ClassifyPinnacleResponse(map[string]interface{}{
		"req_id": "N/A",
		"status": map[string]interface{}{
			"reason": "Invalid Credentials ( Account Invalid )",
			"code":   "306",
			"info":   "REJECTED",
		},
	})
	if status != outcome.FailedFinal {
		t.Fatalf("outcome = %q", status)
	}
}

func TestBuildPinnacleGenericJSONPayload(t *testing.T) {
	payload, err := pinnaclepayloads.BuildGenericJSONPayload(extapimodels.SmsRequestBody{
		Mobile:        "7014850582",
		CommId:        "WC-API-ENGINE-TRUSTFIN-abc-123",
		DltTemplateId: 1777179481882928570,
	}, "test-access-key", "TRUSFN",
		"Rs 1 lakh tak ka loan paane ka mauka. Jet Fund par apna option abhi explore karein. https://loanapply.jetfund.in/auth?partner_id=Trustfin&utm_medium=SMS&utm_campaign=7014850582_RJ TRUSTFIN",
		"1701178357752959245")
	if err != nil {
		t.Fatal(err)
	}
	if payload["version"] != "1.0" || payload["accesskey"] != "test-access-key" {
		t.Fatalf("payload=%#v", payload)
	}
	msgs, ok := payload["messages"].([]map[string]interface{})
	if !ok || len(msgs) != 1 {
		t.Fatalf("messages=%T %#v", payload["messages"], payload["messages"])
	}
	dest, _ := msgs[0]["dest"].([]string)
	if len(dest) != 1 || dest[0] != "7014850582" {
		t.Fatalf("dest=%v", msgs[0]["dest"])
	}
	if msgs[0]["header"] != "TRUSFN" || msgs[0]["type"] != "PM" {
		t.Fatalf("header/type=%v/%v", msgs[0]["header"], msgs[0]["type"])
	}
	if msgs[0]["dlt_template_id"] != "1777179481882928570" || msgs[0]["dlt_entity_id"] != "1701178357752959245" {
		t.Fatalf("dlt fields=%v %v", msgs[0]["dlt_template_id"], msgs[0]["dlt_entity_id"])
	}
	if msgs[0]["app_country"] != "1" || msgs[0]["country_cd"] != "91" {
		t.Fatalf("country=%v %v", msgs[0]["app_country"], msgs[0]["country_cd"])
	}
	if msgs[0]["url_shortner"] != "1" || msgs[0]["urltrack"] != "1" {
		t.Fatalf("link flags url_shortner=%v urltrack=%v", msgs[0]["url_shortner"], msgs[0]["urltrack"])
	}
}

func TestBuildPinnacleGenericJSONPayloadOmitsLinkFlagsWithoutURL(t *testing.T) {
	payload, err := pinnaclepayloads.BuildGenericJSONPayload(extapimodels.SmsRequestBody{
		Mobile: "7014850582",
	}, "test-access-key", "TRUSFN", "Plain text without a link TRUSTFIN", "1701178357752959245")
	if err != nil {
		t.Fatal(err)
	}
	msgs := payload["messages"].([]map[string]interface{})
	if _, ok := msgs[0]["url_shortner"]; ok {
		t.Fatal("url_shortner should be omitted when msg has no URL")
	}
	if _, ok := msgs[0]["urltrack"]; ok {
		t.Fatal("urltrack should be omitted when msg has no URL")
	}
}

func TestBuildPinnacleGenericJSONPayloadCampaignNameTrustfinOnly(t *testing.T) {
	build := func(client, base string) map[string]interface{} {
		payload, err := pinnaclepayloads.BuildGenericJSONPayload(extapimodels.SmsRequestBody{
			Mobile: "7014850582", Client: client, Base: base,
		}, "test-access-key", "TRUSTF", "Plain text TRUSTFIN", "1701178357752959245")
		if err != nil {
			t.Fatal(err)
		}
		return payload["messages"].([]map[string]interface{})[0]
	}
	if got := build("trustfin", " jetfund_test ")["campaignname"]; got != "jetfund_test" {
		t.Fatalf("trustfin campaignname=%v", got)
	}
	if _, ok := build("trustfin", "")["campaignname"]; ok {
		t.Fatal("campaignname should be omitted when Base is blank")
	}
	if _, ok := build("wecredit", "jetfund_test")["campaignname"]; ok {
		t.Fatal("campaignname should be omitted for non-Trustfin clients")
	}
	if _, ok := build("api-engine-trustfin", "jetfund_test")["campaignname"]; ok {
		t.Fatal("campaignname should be omitted for api-engine-trustfin")
	}
}

func TestNormalizePinnacleMSISDN(t *testing.T) {
	got, err := pinnaclepayloads.NormalizeMSISDN("7014850582")
	if err != nil {
		t.Fatal(err)
	}
	if got != "917014850582" {
		t.Fatalf("got %q", got)
	}
	got, err = pinnaclepayloads.NormalizeMSISDN("917014850582")
	if err != nil || got != "917014850582" {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestBuildPinnacleJSONPayloadConsoleShape(t *testing.T) {
	payload, err := pinnaclepayloads.BuildConsoleJSONPayload(extapimodels.SmsRequestBody{
		Mobile:        "7014850582",
		CommId:        "WC-WECREDIT-abc-123",
		DltTemplateId: 1777178764367201169,
		Base:          "Process-1",
	}, "WECRLP", "Abhi explore karein https://branch.co/BRNCHI/BBqHUGs WeCredit", "1701170417883448407")
	if err != nil {
		t.Fatal(err)
	}
	if payload["sender"] != "WECRLP" {
		t.Fatalf("sender=%v", payload["sender"])
	}
	if payload["messagetype"] != "CLICK" {
		t.Fatalf("messagetype=%v want CLICK", payload["messagetype"])
	}
	if payload["dlttempid"] != "1777178764367201169" {
		t.Fatalf("dlttempid=%v", payload["dlttempid"])
	}
	if payload["dltentityid"] != "1701170417883448407" {
		t.Fatalf("dltentityid=%v", payload["dltentityid"])
	}
	msgs, ok := payload["message"].([]map[string]interface{})
	if !ok || len(msgs) != 1 {
		t.Fatalf("message=%T %#v", payload["message"], payload["message"])
	}
	if msgs[0]["number"] != "917014850582" {
		t.Fatalf("number=%v", msgs[0]["number"])
	}
	if !strings.Contains(msgs[0]["text"].(string), "https://branch.co/") {
		t.Fatalf("text=%v", msgs[0]["text"])
	}
	uid, _ := msgs[0]["clientuid"].(string)
	if uid == "" || strings.ContainsAny(uid, "-_") {
		t.Fatalf("clientuid should be alphanumeric, got %q", uid)
	}
	if msgs[0]["extrares"] != "Process-1" {
		t.Fatalf("extrares=%v want Process-1", msgs[0]["extrares"])
	}
}

func TestBuildPinnacleJSONPayloadOmitsEmptyExtrares(t *testing.T) {
	payload, err := pinnaclepayloads.BuildConsoleJSONPayload(extapimodels.SmsRequestBody{
		Mobile: "9220146969",
		Base:   "   ",
	}, "WECRLP", "Abhi explore karein  wecredit.co.in WeCredit", "1701170417883448407")
	if err != nil {
		t.Fatal(err)
	}
	msgs, ok := payload["message"].([]map[string]interface{})
	if !ok || len(msgs) != 1 {
		t.Fatalf("message=%T %#v", payload["message"], payload["message"])
	}
	if _, present := msgs[0]["extrares"]; present {
		t.Fatalf("extrares should be omitted when Base is blank, got %v", msgs[0]["extrares"])
	}
}

func TestBuildPinnacleJSONPayloadCLICKWithoutURL(t *testing.T) {
	payload, err := pinnaclepayloads.BuildConsoleJSONPayload(extapimodels.SmsRequestBody{
		Mobile: "9220146969",
	}, "WECRLP", "Abhi explore karein  wecredit.co.in WeCredit", "1701170417883448407")
	if err != nil {
		t.Fatal(err)
	}
	if payload["messagetype"] != "CLICK" {
		t.Fatalf("messagetype=%v want CLICK", payload["messagetype"])
	}
}
