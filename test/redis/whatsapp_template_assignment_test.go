package redis_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/wecredit/communication-sdk/internal/redis"
)

type memoryWhatsappTemplateKV struct {
	mu       sync.Mutex
	values   map[string]string
	counters map[string]int64
}

func newMemoryWhatsappTemplateKV() *memoryWhatsappTemplateKV {
	return &memoryWhatsappTemplateKV{
		values:   map[string]string{},
		counters: map[string]int64{},
	}
}

func (m *memoryWhatsappTemplateKV) Get(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.values[key]
	if !ok {
		return "", redis.ErrWhatsappTemplateAssignmentMiss
	}
	return v, nil
}

func (m *memoryWhatsappTemplateKV) Set(_ context.Context, key, value string, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[key] = value
	return nil
}

func (m *memoryWhatsappTemplateKV) Incr(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[key]++
	return m.counters[key], nil
}

func TestCsvFallbackStickyNamespaceDoesNotCollide(t *testing.T) {
	store := newMemoryWhatsappTemplateKV()
	restore := redis.SetWhatsappTemplateKVForTest(store)
	defer restore()

	catalog := []redis.WhatsappTemplateCatalogEntry{
		{TemplateName: "t1", Vendor: "SINCH", AppId: "a1"},
		{TemplateName: "t2", Vendor: "SINCH", AppId: "a1"},
	}
	ctx := context.Background()
	// Same sticky id "1" under different sources must not share the sticky key.
	a1, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "csvfallback", "1", "", "a1", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "marketing", "1", "", "a1", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	csvKey := "wa:tmpl:assigned:wecredit:demo:csvfallback:1"
	mktKey := "wa:tmpl:assigned:wecredit:demo:marketing:1"
	if _, ok := store.values[csvKey]; !ok {
		t.Fatalf("missing sticky key %s keys=%v", csvKey, store.values)
	}
	if _, ok := store.values[mktKey]; !ok {
		t.Fatalf("missing sticky key %s keys=%v", mktKey, store.values)
	}
	if len(store.values) < 2 {
		t.Fatalf("expected separate sticky keys, got %v", store.values)
	}

	// Shared AppId counter advances RR: consecutive assigns with a 2-template catalog must differ.
	if a1.TemplateName == a2.TemplateName {
		t.Fatalf("expected RR to advance across sources sharing counters; both=%s", a1.TemplateName)
	}
	if a1.TemplateName != "t1" || a2.TemplateName != "t2" {
		t.Fatalf("RR order got a1=%s a2=%s want t1 then t2", a1.TemplateName, a2.TemplateName)
	}

	stickyAgain, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "csvfallback", "1", "", "a1", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if stickyAgain.TemplateName != a1.TemplateName {
		t.Fatalf("sticky miss: got %s want %s", stickyAgain.TemplateName, a1.TemplateName)
	}
}

func TestResolveWhatsappTemplateIdentityIgnoresStaleStickyOnInputChange(t *testing.T) {
	store := newMemoryWhatsappTemplateKV()
	restore := redis.SetWhatsappTemplateKVForTest(store)
	defer restore()

	catalog := []redis.WhatsappTemplateCatalogEntry{
		{TemplateName: "t1", Vendor: "SINCH", AppId: "a1"},
		{TemplateName: "t2", Vendor: "SINCH", AppId: "a2"},
	}
	ctx := context.Background()
	first, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "csvfallback", "row-1", "", "a1", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if first.AppId != "a1" {
		t.Fatalf("first=%+v", first)
	}
	// Same sticky id, but AppId input changed — must not return the cached a1 tuple.
	second, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "csvfallback", "row-1", "", "a2", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if second.AppId != "a2" || second.TemplateName != "t2" {
		t.Fatalf("stale sticky reused: got %+v", second)
	}
}

func TestResolveWhatsappTemplateIdentityIgnoresStickyWhenCatalogDropsTemplate(t *testing.T) {
	store := newMemoryWhatsappTemplateKV()
	restore := redis.SetWhatsappTemplateKVForTest(store)
	defer restore()

	catalog := []redis.WhatsappTemplateCatalogEntry{
		{TemplateName: "t1", Vendor: "SINCH", AppId: "a1"},
		{TemplateName: "t2", Vendor: "SINCH", AppId: "a1"},
	}
	ctx := context.Background()
	first, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "csvfallback", "row-2", "", "a1", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	// Deactivate the sticky template; blank link must still reject stale cache.
	activeOnly := []redis.WhatsappTemplateCatalogEntry{
		{TemplateName: "t2", Vendor: "SINCH", AppId: "a1"},
	}
	if first.TemplateName == "t2" {
		activeOnly = []redis.WhatsappTemplateCatalogEntry{
			{TemplateName: "t1", Vendor: "SINCH", AppId: "a1"},
		}
	}
	second, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "csvfallback", "row-2", "", "a1", "SINCH", "", activeOnly)
	if err != nil {
		t.Fatal(err)
	}
	if second.TemplateName == first.TemplateName {
		t.Fatalf("deactivated sticky reused: first=%+v second=%+v", first, second)
	}
	if second.TemplateName != activeOnly[0].TemplateName {
		t.Fatalf("expected re-resolve to remaining template, got %+v", second)
	}
}
