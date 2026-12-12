package csvfallback_test

import (
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/internal/csvfallback"
)

func TestEventIDRoundTrip(t *testing.T) {
	id := csvfallback.EventID("wa-fallback-2026-12-12", "runabc", 42)
	want := "csvfallback/wa-fallback-2026-12-12/runabc/42"
	if id != want {
		t.Fatalf("EventID=%q want %q", id, want)
	}
	job, runID, line, ok := csvfallback.ParseEventID(id)
	if !ok || job != "wa-fallback-2026-12-12" || runID != "runabc" || line != 42 {
		t.Fatalf("ParseEventID => %q %q %d %v", job, runID, line, ok)
	}
}

func TestParseEventIDLegacy(t *testing.T) {
	job, runID, line, ok := csvfallback.ParseEventID("csvfallback/job-a/9")
	if !ok || job != "job-a" || runID != "" || line != 9 {
		t.Fatalf("legacy ParseEventID => %q %q %d %v", job, runID, line, ok)
	}
}

func TestNewRunIDFreshStartsDiffer(t *testing.T) {
	a := csvfallback.NewRunID()
	b := csvfallback.NewRunID()
	if a == "" || b == "" || a == b {
		t.Fatalf("NewRunID a=%q b=%q", a, b)
	}
	id1 := csvfallback.EventID("job", a, 1)
	id2 := csvfallback.EventID("job", b, 1)
	if id1 == id2 {
		t.Fatalf("restart EventIds collided: %s", id1)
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
	if got := csvfallback.StickyID("demo", "run1", 7); got != "demo/run1/7" {
		t.Fatalf("StickyID=%q", got)
	}
	if strings.Contains(csvfallback.StickyID("demo", "run1", 7), "//") {
		t.Fatal("unexpected empty sticky segment")
	}
}
