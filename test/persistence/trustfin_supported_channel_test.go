package persistence_test

import (
	"testing"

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

	if _, ok := persistence.SupportedChannelMapperForTest("trustfin:sms"); ok {
		t.Fatal("trustfin:sms must stay unsupported in v1")
	}
}
