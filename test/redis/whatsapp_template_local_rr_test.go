package redis_test

import (
	"context"
	"testing"

	"github.com/wecredit/communication-sdk/internal/redis"
)

func TestResolveWhatsappTemplateIdentityLocalRoundRobin(t *testing.T) {
	counters := &redis.LocalWhatsappTemplateCounters{}
	catalog := []redis.WhatsappTemplateCatalogEntry{
		{TemplateName: "t1", Vendor: "SINCH", AppId: "a1"},
		{TemplateName: "t2", Vendor: "SINCH", AppId: "a1"},
		{TemplateName: "t3", Vendor: "SINCH", AppId: "a2"},
		{TemplateName: "t4", Vendor: "SINCH", AppId: "a2"},
	}
	ctx := context.Background()

	// Neither blank: equal across AppIds, then within AppId.
	var appHits [2]int
	var tplByApp = map[string]map[string]int{
		"a1": {},
		"a2": {},
	}
	for i := 0; i < 40; i++ {
		got, err := redis.ResolveWhatsappTemplateIdentityLocal(ctx, "wecredit", "demo", "", "", "", "", catalog, counters)
		if err != nil {
			t.Fatal(err)
		}
		switch got.AppId {
		case "a1":
			appHits[0]++
		case "a2":
			appHits[1]++
		default:
			t.Fatalf("unexpected AppId %q", got.AppId)
		}
		tplByApp[got.AppId][got.TemplateName]++
	}
	if appHits[0] != 20 || appHits[1] != 20 {
		t.Fatalf("AppId fairness got a1=%d a2=%d want 20/20", appHits[0], appHits[1])
	}
	if tplByApp["a1"]["t1"] != 10 || tplByApp["a1"]["t2"] != 10 {
		t.Fatalf("a1 template RR got %#v", tplByApp["a1"])
	}
	if tplByApp["a2"]["t3"] != 10 || tplByApp["a2"]["t4"] != 10 {
		t.Fatalf("a2 template RR got %#v", tplByApp["a2"])
	}
}

func TestResolveWhatsappTemplateIdentityLocalNoSticky(t *testing.T) {
	counters := &redis.LocalWhatsappTemplateCounters{}
	catalog := []redis.WhatsappTemplateCatalogEntry{
		{TemplateName: "t1", Vendor: "SINCH", AppId: "a1"},
		{TemplateName: "t2", Vendor: "SINCH", AppId: "a1"},
	}
	ctx := context.Background()
	first, err := redis.ResolveWhatsappTemplateIdentityLocal(ctx, "wecredit", "demo", "", "a1", "SINCH", "", catalog, counters)
	if err != nil {
		t.Fatal(err)
	}
	second, err := redis.ResolveWhatsappTemplateIdentityLocal(ctx, "wecredit", "demo", "", "a1", "SINCH", "", catalog, counters)
	if err != nil {
		t.Fatal(err)
	}
	if first.TemplateName == second.TemplateName {
		t.Fatalf("expected local RR to advance without sticky; both=%s", first.TemplateName)
	}
}

func TestResolveWhatsappTemplateIdentityLocalRequiresCounters(t *testing.T) {
	_, err := redis.ResolveWhatsappTemplateIdentityLocal(
		context.Background(), "wecredit", "demo", "", "", "", "",
		[]redis.WhatsappTemplateCatalogEntry{{TemplateName: "t1", Vendor: "SINCH", AppId: "a1"}},
		nil,
	)
	if err == nil {
		t.Fatal("expected nil counters error")
	}
}
