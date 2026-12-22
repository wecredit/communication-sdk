package persistence_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/persistence"
)

func TestSupportedChannelIncludesTrustfinWhatsapp(t *testing.T) {
	mapper, ok := persistence.SupportedChannelMapperForTest("trustfin:whatsapp")
	if !ok {
		t.Fatal("trustfin:whatsapp must be a supported async lane")
	}
	if mapper != persistence.MapperMarketingWhatsapp {
		t.Fatalf("mapper = %q, want %q", mapper, persistence.MapperMarketingWhatsapp)
	}

}

func TestSupportedChannelIncludesTrustfinSMS(t *testing.T) {
	mapper, ok := persistence.SupportedChannelMapperForTest("trustfin:sms")
	if !ok {
		t.Fatal("trustfin:sms must be a supported async lane")
	}
	if mapper != persistence.MapperMarketingSMS {
		t.Fatalf("mapper = %q, want %q", mapper, persistence.MapperMarketingSMS)
	}
}

func TestTrustfinWhatsappAsyncEnabledWithAppConfigOverrides(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })

	config.Configs.CommAsyncWriteChannels = "wecredit:sms,wecredit:whatsapp,trustfin:whatsapp"
	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:sms:10000,wecredit:whatsapp:10000,trustfin:whatsapp:10000"
	config.Configs.CommWriteWorkerOverrides = "wecredit:whatsapp:2,wecredit:sms:1,trustfin:whatsapp:2"

	if !persistence.AsyncEnabled("trustfin", "whatsapp") {
		t.Fatal("trustfin:whatsapp must enable when channel + budget overrides are set")
	}
	if !persistence.AsyncEnabled("TRUSTFIN", "WHATSAPP") {
		t.Fatal("AsyncEnabled must be case-insensitive for trustfin:whatsapp")
	}

	workers, err := config.CommWriteWorkerCount(config.Configs.CommWriteWorkerOverrides, "trustfin", "whatsapp")
	if err != nil {
		t.Fatalf("CommWriteWorkerCount: %v", err)
	}
	if workers != 2 {
		t.Fatalf("trustfin write workers = %d, want 2", workers)
	}

	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:whatsapp:10000"
	if persistence.AsyncEnabled("trustfin", "whatsapp") {
		t.Fatal("trustfin:whatsapp must stay off without its own stream budget")
	}
}

func TestTrustfinWriteAffinityIsMarketingFamily(t *testing.T) {
	if got := persistence.WriteAffinityFamilyForTest("trustfin"); got != "wecredit" {
		t.Fatalf("trustfin family = %q, want wecredit", got)
	}
	if got := persistence.WriteAffinityFamilyForTest("WeCredit"); got != "wecredit" {
		t.Fatalf("wecredit family = %q, want wecredit", got)
	}
	if got := persistence.WriteAffinityFamilyForTest("zapcash"); got != "zapcash" {
		t.Fatalf("zapcash family = %q, want zapcash", got)
	}
}

func TestTrustfinSMSAsyncEnabledWithAppConfigOverrides(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })

	config.Configs.CommAsyncWriteChannels = "wecredit:sms,trustfin:sms"
	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:sms:10000,trustfin:sms:10000"
	config.Configs.CommWriteWorkerOverrides = "wecredit:sms:1,trustfin:sms:1"

	if !persistence.AsyncEnabled("trustfin", "SMS") {
		t.Fatal("trustfin:sms must enable when channel + budget overrides are set")
	}
	if err := config.ValidateCommWriteWorkerOverrides(config.Configs.CommWriteWorkerOverrides); err != nil {
		t.Fatalf("trustfin:sms worker override rejected: %v", err)
	}
	workers, err := config.CommWriteWorkerCount(config.Configs.CommWriteWorkerOverrides, "trustfin", "sms")
	if err != nil || workers != 1 {
		t.Fatalf("trustfin:sms workers = %d, err = %v", workers, err)
	}

	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:sms:10000"
	if persistence.AsyncEnabled("trustfin", "sms") {
		t.Fatal("trustfin:sms must stay off without its own stream budget")
	}
}
