package config_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

func TestWhatsappMarketingOutputTableForClient(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs.CommWhatsappMarketingOutputTable = "dbo.CommWhatsappMarketingOutput"

	if got := config.WhatsappMarketingOutputTableForClient("wecredit"); got != "dbo.CommWhatsappMarketingOutput" {
		t.Fatalf("wecredit table = %q", got)
	}
	if got := config.WhatsappMarketingOutputTableForClient("trustfin"); got != variables.TrustfinCommWhatsappMarketingOutputTable {
		t.Fatalf("trustfin table = %q", got)
	}
	if got := config.WhatsappMarketingOutputTableForClient(" TrustFin "); got != variables.TrustfinCommWhatsappMarketingOutputTable {
		t.Fatalf("trimmed trustfin table = %q", got)
	}
}

func TestMarketingSMSTablesForClient(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs.CommMarketingInputTable = "dbo.CommMarketingInput"
	config.Configs.CommDispatchTrackingTable = "dbo.CommDispatchTracking"

	input, tracking := config.MarketingSMSTablesForClient("wecredit")
	if input != "dbo.CommMarketingInput" || tracking != "dbo.CommDispatchTracking" {
		t.Fatalf("wecredit tables = %q, %q", input, tracking)
	}
	input, tracking = config.MarketingSMSTablesForClient(" TrustFin ")
	if input != variables.TrustfinCommMarketingInputTable || tracking != variables.TrustfinCommDispatchTrackingTable {
		t.Fatalf("trustfin tables = %q, %q", input, tracking)
	}
	for _, client := range []string{"api-engine-trustfin", "API-Engine-WeCredit"} {
		if input, tracking = config.MarketingSMSTablesForClient(client); input != "" || tracking != "" {
			t.Fatalf("%s tables = %q, %q; want blank", client, input, tracking)
		}
	}
}
