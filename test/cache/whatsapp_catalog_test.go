package cache_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/internal/models/apiModels"
	"github.com/wecredit/communication-sdk/pkg/cache"
)

func TestListActiveWhatsappTemplatesFromSnapshot(t *testing.T) {
	rows := []apiModels.Templatedetails{
		{
			Id: 20, Process: "demo", Client: "wecredit", Channel: "WHATSAPP",
			Vendor: "SINCH", TemplateName: "t2", AppId: "a1", Link: "https://b.example", IsActive: true,
		},
		{
			Id: 10, Process: "demo", Client: "wecredit", Channel: "WHATSAPP",
			Vendor: "SINCH", TemplateName: "t1", AppId: "a1", Link: "https://a.example", IsActive: true,
		},
		{
			Id: 11, Process: "demo", Client: "wecredit", Channel: "SMS",
			Vendor: "SINCH", TemplateName: "sms", DltTemplateId: 1, IsActive: true,
		},
		{
			Id: 12, Process: "other", Client: "wecredit", Channel: "WHATSAPP",
			Vendor: "TIMES", TemplateName: "skip", AppId: "x", IsActive: true,
		},
		{
			Id: 13, Process: "demo", Client: "wecredit", Channel: "WHATSAPP",
			Vendor: "TIMES", TemplateName: "inactive", AppId: "a2", IsActive: false,
		},
	}
	snapshot, err := cache.BuildTemplateSnapshot(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.InstallTemplateSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}

	got, err := cache.ListActiveWhatsappTemplates("WeCredit", "DEMO")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d want 2: %+v", len(got), got)
	}
	if got[0].Id != 10 || got[0].TemplateName != "t1" {
		t.Fatalf("order/first %+v", got[0])
	}
	if got[1].Id != 20 || got[1].TemplateName != "t2" {
		t.Fatalf("second %+v", got[1])
	}
}
