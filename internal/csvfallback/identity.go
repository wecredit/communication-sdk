package csvfallback

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

const (
	// Source is the CommApiRequestBody.Source value for this lane.
	Source = "csvfallback"
	// StickySource was the Redis wa:tmpl:assigned namespace for CSV fallback.
	// Publish now uses in-memory RR (no sticky); kept for EventId/docs compatibility.
	StickySource = "csvfallback"
	// EventIdPrefix is the EventId scheme: csvfallback/{jobName}/{runID}/{lineNo}
	// (legacy without runID: csvfallback/{jobName}/{lineNo}).
	EventIdPrefix = "csvfallback/"
)

func isAllowedJobNameRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '-' || r == '_'
}

func isAllowedRunIDRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '-' || r == '_'
}

// SanitizeJobName keeps ASCII [A-Za-z0-9_-] only; other runes become '_'; empty becomes "job".
func SanitizeJobName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "job"
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if isAllowedJobNameRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "job"
	}
	return out
}

// ValidateJobName rejects names that would collide after sanitization (e.g. batch/a vs batch?a).
func ValidateJobName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("job name is required")
	}
	for _, r := range trimmed {
		if !isAllowedJobNameRune(r) {
			return "", fmt.Errorf("job name must contain only ASCII letters, digits, '_' or '-'")
		}
	}
	return trimmed, nil
}

// NewRunID returns a fresh publish-run id so EventId / sticky keys do not collide across restarts.
func NewRunID() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")
}

func sanitizeRunID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "run"
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if isAllowedRunIDRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "run"
	}
	return out
}

// EventID builds csvfallback/{jobName}/{runID}/{lineNo}.
func EventID(jobName, runID string, lineNo int64) string {
	return fmt.Sprintf("%s%s/%s/%d", EventIdPrefix, SanitizeJobName(jobName), sanitizeRunID(runID), lineNo)
}

// StickyID builds the RR sticky id {jobName}/{runID}/{lineNo}.
func StickyID(jobName, runID string, lineNo int64) string {
	return fmt.Sprintf("%s/%s/%d", SanitizeJobName(jobName), sanitizeRunID(runID), lineNo)
}

// ParseEventID extracts jobName, runID, and lineNo from
// csvfallback/{job}/{run}/{line} or legacy csvfallback/{job}/{line}.
func ParseEventID(eventID string) (jobName, runID string, lineNo int64, ok bool) {
	eventID = strings.TrimSpace(eventID)
	if !strings.HasPrefix(eventID, EventIdPrefix) {
		return "", "", 0, false
	}
	rest := eventID[len(EventIdPrefix):]
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 2:
		jobName = parts[0]
		n, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || n < 1 || jobName == "" {
			return "", "", 0, false
		}
		return jobName, "", n, true
	case 3:
		jobName = parts[0]
		runID = parts[1]
		n, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || n < 1 || jobName == "" || runID == "" {
			return "", "", 0, false
		}
		return jobName, runID, n, true
	default:
		return "", "", 0, false
	}
}
