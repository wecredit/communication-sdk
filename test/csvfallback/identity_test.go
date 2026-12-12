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
	// Non-ASCII letters must not pass through as-is (ASCII allowlist).
	if got := csvfallback.SanitizeJobName("café"); got != "caf_" {
		t.Fatalf("non-ASCII SanitizeJobName=%q", got)
	}
}

func TestValidateJobNameRejectsCollisionRisk(t *testing.T) {
	if _, err := csvfallback.ValidateJobName("batch/a"); err == nil {
		t.Fatal("expected reject for batch/a")
	}
	if _, err := csvfallback.ValidateJobName("batch?a"); err == nil {
		t.Fatal("expected reject for batch?a")
	}
	got, err := csvfallback.ValidateJobName("batch_a")
	if err != nil || got != "batch_a" {
		t.Fatalf("ValidateJobName batch_a => %q %v", got, err)
	}
}

func TestStickyID(t *testing.T) {
	if got := csvfallback.StickyID("demo", 7); got != "demo/7" {
		t.Fatalf("StickyID=%q", got)
	}
}
