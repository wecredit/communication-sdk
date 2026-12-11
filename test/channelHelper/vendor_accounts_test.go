package channelHelper_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

func TestIsWeCreditFamily(t *testing.T) {
	if !channelHelper.IsWeCreditFamily("wecredit") || !channelHelper.IsWeCreditFamily("api-engine-wecredit") {
		t.Fatal("expected WeCredit family")
	}
	if channelHelper.IsWeCreditFamily("trustfin") || channelHelper.IsWeCreditFamily("api-engine-trustfin") {
		t.Fatal("trustfin must not be WeCredit family")
	}
}

func TestInventoryClient(t *testing.T) {
	cases := []struct {
		wire, source, want string
	}{
		{"wecredit", "apiengine", channelHelper.InventoryAPIEngineWeCredit},
		{"", "apiengine", channelHelper.InventoryAPIEngineWeCredit},
		{"trustfin", "apiengine", channelHelper.InventoryAPIEngineTrustfin},
		{"TrustFin", "APIENGINE", channelHelper.InventoryAPIEngineTrustfin},
		{channelHelper.InventoryAPIEngineTrustfin, "apiengine", channelHelper.InventoryAPIEngineTrustfin},
		{channelHelper.InventoryAPIEngineWeCredit, "apiengine", channelHelper.InventoryAPIEngineWeCredit},
		{"wecredit", "marketing", variables.WeCredit},
		{"trustfin", "", variables.TrustFin},
		{"zapcash", "apiengine", "zapcash"},
	}
	for _, tc := range cases {
		got := channelHelper.InventoryClient(tc.wire, tc.source)
		if got != tc.want {
			t.Fatalf("InventoryClient(%q,%q)=%q want %q", tc.wire, tc.source, got, tc.want)
		}
		if channelHelper.RateLimitClient(tc.wire, tc.source) != got {
			t.Fatalf("RateLimitClient must match InventoryClient for %q/%q", tc.wire, tc.source)
		}
	}
}

func TestSelectVendorAccountPicksPriorityThenId(t *testing.T) {
	cache.InitializeCache()
	c := cache.GetCache()
	rows := []cache.VendorAccountRow{
		{
			Id: 2, Client: "api-engine-trustfin", Channel: "SMS", Vendor: "PINNACLE",
			AccountName: "second", Priority: 20, IsActive: 1, HealthStatus: "healthy",
			ApiUrl: "https://example/b", ApiKey: "key-b", SenderId: "B",
		},
		{
			Id: 1, Client: "api-engine-trustfin", Channel: "SMS", Vendor: "PINNACLE",
			AccountName: "first", Priority: 10, IsActive: 1, HealthStatus: "healthy",
			ApiUrl: "https://example/a", ApiKey: "key-a", SenderId: "A",
		},
		{
			Id: 3, Client: "api-engine-trustfin", Channel: "SMS", Vendor: "PINNACLE",
			AccountName: "inactive", Priority: 1, IsActive: 0, HealthStatus: "healthy",
		},
		{
			Id: 4, Client: "api-engine-wecredit", Channel: "SMS", Vendor: "PINNACLE",
			AccountName: "other-client", Priority: 1, IsActive: 1, HealthStatus: "healthy",
		},
	}
	if !c.Set(cache.VendorAccountsData, rows) {
		t.Fatal("failed to set vendor accounts cache")
	}
	c.Wait()

	acct, ok := channelHelper.SelectVendorAccount("api-engine-trustfin", "SMS", "PINNACLE")
	if !ok {
		t.Fatal("expected account")
	}
	if acct.AccountName != "first" || acct.Id != 1 {
		t.Fatalf("got %#v, want first/id=1", acct)
	}

	if _, ok := channelHelper.SelectVendorAccount("api-engine-trustfin", "SMS", "SINCH"); ok {
		t.Fatal("expected no SINCH row")
	}
}

func TestApplyVendorAccountToSmsRequest(t *testing.T) {
	req := extapimodels.SmsRequestBody{}
	channelHelper.ApplyVendorAccountToSmsRequest(&req, channelHelper.VendorAccount{
		AccountName: "acct",
		ApiUrl:      "https://api.example/sms/json",
		ApiKey:      "secret",
		SenderId:    "TRUSFN",
		DltEntityId: "entity-1",
	})
	if req.AccountName != "acct" || req.AccountApiKey != "secret" {
		t.Fatalf("overlay missing: %#v", req)
	}
	if req.TemplateHeader != "TRUSFN" {
		t.Fatalf("TemplateHeader=%q", req.TemplateHeader)
	}
	if req.TemplateEntityId != "entity-1" {
		t.Fatalf("TemplateEntityId=%q", req.TemplateEntityId)
	}
}

func TestResolveSmsVendorAccountEnvFallbackWhenEmpty(t *testing.T) {
	cache.InitializeCache()
	c := cache.GetCache()
	_ = c.Set(cache.VendorAccountsData, []cache.VendorAccountRow{})
	c.Wait()

	req := extapimodels.SmsRequestBody{}
	_, ok := channelHelper.ResolveSmsVendorAccount("trustfin", "apiengine", "SMS", "PINNACLE", &req)
	if ok {
		t.Fatal("empty inventory must fall back (ok=false)")
	}
	if req.AccountApiKey != "" {
		t.Fatal("must not set account overlay without a row")
	}
}

func TestFirstNonEmpty(t *testing.T) {
	if got := channelHelper.FirstNonEmpty("  ", "a", "b"); got != "a" {
		t.Fatalf("got %q want a", got)
	}
	if got := channelHelper.FirstNonEmpty("", "  "); got != "" {
		t.Fatalf("got %q want empty", got)
	}
}

func TestSmsAccountOrEnvNoEnvSpliceWhenResolved(t *testing.T) {
	if got := channelHelper.SmsAccountOrEnv("acct-url", "env-url", true); got != "acct-url" {
		t.Fatalf("resolved account URL = %q", got)
	}
	if got := channelHelper.SmsAccountOrEnv("", "env-key", true); got != "" {
		t.Fatalf("resolved blank must not splice ENV, got %q", got)
	}
	if got := channelHelper.SmsAccountOrEnv("", "env-key", false); got != "env-key" {
		t.Fatalf("unresolved blank must use ENV, got %q", got)
	}
	if got := channelHelper.SmsAccountOrEnv("acct-key", "env-key", false); got != "acct-key" {
		t.Fatalf("unresolved prefers account when set, got %q", got)
	}
}

func TestApplyVendorAccountMarksResolved(t *testing.T) {
	req := extapimodels.SmsRequestBody{}
	channelHelper.ApplyVendorAccountToSmsRequest(&req, channelHelper.VendorAccount{
		AccountName: "acct",
		ApiUrl:      "https://transapi.example/genericapi/JSONGenericReceiver",
		ApiKey:      "",
		SenderId:    "TRUSFN",
	})
	if !req.AccountResolved {
		t.Fatal("expected AccountResolved after inventory overlay")
	}
	if req.AccountApiKey != "" {
		t.Fatal("blank inventory ApiKey must stay blank")
	}
	// Hit* must not splice ENV when AccountResolved — SmsAccountOrEnv gate.
	if got := channelHelper.SmsAccountOrEnv(req.AccountApiKey, "wecredit-console-key", req.AccountResolved); got != "" {
		t.Fatalf("must not mix Generic URL row with Console ENV key, got %q", got)
	}
}
