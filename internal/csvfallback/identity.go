package csvfallback

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// Source is the CommApiRequestBody.Source value for this lane.
	Source = "csvfallback"
	// StickySource namespaces wa:tmpl:assigned keys for CSV fallback.
	StickySource = "csvfallback"
	// EventIdPrefix is the EventId scheme: csvfallback/{jobName}/{lineNo}
	EventIdPrefix = "csvfallback/"
)

func isAllowedJobNameRune(r rune) bool {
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

// EventID builds csvfallback/{jobName}/{lineNo}.
func EventID(jobName string, lineNo int64) string {
	return fmt.Sprintf("%s%s/%d", EventIdPrefix, SanitizeJobName(jobName), lineNo)
}

// StickyID builds the RR sticky id {jobName}/{lineNo}.
func StickyID(jobName string, lineNo int64) string {
	return fmt.Sprintf("%s/%d", SanitizeJobName(jobName), lineNo)
}

// ParseEventID extracts jobName and lineNo from csvfallback/{job}/{line}.
func ParseEventID(eventID string) (jobName string, lineNo int64, ok bool) {
	eventID = strings.TrimSpace(eventID)
	if !strings.HasPrefix(eventID, EventIdPrefix) {
		return "", 0, false
	}
	rest := eventID[len(EventIdPrefix):]
	slash := strings.LastIndexByte(rest, '/')
	if slash <= 0 || slash >= len(rest)-1 {
		return "", 0, false
	}
	jobName = rest[:slash]
	n, err := strconv.ParseInt(rest[slash+1:], 10, 64)
	if err != nil || n < 1 {
		return "", 0, false
	}
	return jobName, n, true
}
