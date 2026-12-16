package csvfallback_test

import (
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/internal/csvfallback"
)

func TestJobAndRunLockShareRedisHashTag(t *testing.T) {
	jobKey, lockKey := csvfallback.JobRedisKeys("wa-fallback-dataaaaa2-20261216-1245")
	jobTag := redisHashTag(jobKey)
	lockTag := redisHashTag(lockKey)
	if jobTag == "" || jobTag != lockTag {
		t.Fatalf("keys must share one hash tag, job=%s lock=%s", jobKey, lockKey)
	}
	if jobTag != "wa-fallback-dataaaaa2-20261216-1245" {
		t.Fatalf("hash tag = %q", jobTag)
	}
	if strings.Contains(jobKey, "csvfallback:job:") || strings.Contains(lockKey, "csvfallback:runlock:") {
		t.Fatalf("untagged key shape is a cluster CROSSSLOT: %s %s", jobKey, lockKey)
	}
}

func redisHashTag(key string) string {
	start := strings.IndexByte(key, '{')
	end := strings.IndexByte(key, '}')
	if start < 0 || end <= start {
		return ""
	}
	return key[start+1 : end]
}
