package csvfallback_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/internal/csvfallback"
)

func TestEventIDRoundTrip(t *testing.T) {
	id := csvfallback.EventID("wa-fallback-2026-12-12", 42)
	want := "csvfallback/wa-fallback-2026-12-12/42"
	if id != want {
		t.Fatalf("EventID=%q want %q", id, want)
	}
	job, line, ok := csvfallback.ParseEventID(id)
	if !ok || job != "wa-fallback-2026-12-12" || line != 42 {
		t.Fatalf("ParseEventID => %q %d %v", job, line, ok)
	}
}

func TestSanitizeJobName(t *testing.T) {
	if got := csvfallback.SanitizeJobName("wa fallback!"); got != "wa_fallback_" {
		t.Fatalf("SanitizeJobName=%q", got)
	}
	if got := csvfallback.SanitizeJobName(""); got != "job" {
		t.Fatalf("empty => %q", got)
	}
}

func TestStickyID(t *testing.T) {
	if got := csvfallback.StickyID("demo", 7); got != "demo/7" {
		t.Fatalf("StickyID=%q", got)
	}
}
