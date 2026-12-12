package redis_test

import (
	"context"
	"fmt"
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
	a1, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "csvfallback", "job/1", "", "a1", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "marketing", "1", "", "a1", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	// Different sticky namespaces → independent sticky keys; counters still shared so
	// second call advances RR within AppId.
	if a1.TemplateName == "" || a2.TemplateName == "" {
		t.Fatalf("empty assignment a1=%+v a2=%+v", a1, a2)
	}
	stickyAgain, err := redis.ResolveWhatsappTemplateIdentity(ctx, "wecredit", "demo", "csvfallback", "job/1", "", "a1", "SINCH", "", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if stickyAgain.TemplateName != a1.TemplateName {
		t.Fatalf("sticky miss: got %s want %s", stickyAgain.TemplateName, a1.TemplateName)
	}
	key := fmt.Sprintf("wa:tmpl:assigned:wecredit:demo:csvfallback:job/1")
	if _, ok := store.values[key]; !ok {
		t.Fatalf("missing sticky key %s keys=%v", key, store.values)
	}
}
