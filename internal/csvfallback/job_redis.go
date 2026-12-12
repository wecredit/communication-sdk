package csvfallback

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const (
	JobStatusRunning = "RUNNING"
	JobStatusPaused  = "PAUSED"
	JobStatusDone    = "DONE"
	JobStatusFailed  = "FAILED"

	// JobKeyTTL keeps finished job metadata briefly; active jobs refresh TTL.
	JobKeyTTL = 7 * 24 * time.Hour
)

// JobState is the Redis hash for a CSV publish job.
type JobState struct {
	FilePath       string
	Status         string
	LastLineNo     int64
	PublishedCount int64
	SkippedCount   int64
	UpdatedOn      string
	PauseRequested bool
}

const runLockTTL = 2 * time.Minute

func jobRedisKey(jobName string) string {
	return "csvfallback:job:" + SanitizeJobName(jobName)
}

func runLockKey(jobName string) string {
	return "csvfallback:runlock:" + SanitizeJobName(jobName)
}

// LoadJobState reads csvfallback:job:{jobName}. Missing key returns zero state.
func LoadJobState(ctx context.Context, rdb *goredis.Client, jobName string) (JobState, error) {
	var state JobState
	if rdb == nil {
		return state, fmt.Errorf("redis client not initialized")
	}
	vals, err := rdb.HGetAll(ctx, jobRedisKey(jobName)).Result()
	if err != nil {
		return state, fmt.Errorf("redis hgetall csvfallback job: %w", err)
	}
	if len(vals) == 0 {
		return state, nil
	}
	state.FilePath = vals["filePath"]
	state.Status = vals["status"]
	state.UpdatedOn = vals["updatedOn"]
	state.LastLineNo, _ = strconv.ParseInt(vals["lastLineNo"], 10, 64)
	state.PublishedCount, _ = strconv.ParseInt(vals["publishedCount"], 10, 64)
	state.SkippedCount, _ = strconv.ParseInt(vals["skippedCount"], 10, 64)
	state.PauseRequested = vals["pauseRequested"] == "1" || strings.EqualFold(vals["pauseRequested"], "true")
	return state, nil
}

// SaveJobState writes the full job hash and refreshes TTL.
func SaveJobState(ctx context.Context, rdb *goredis.Client, jobName string, state JobState) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	key := jobRedisKey(jobName)
	if strings.TrimSpace(state.UpdatedOn) == "" {
		state.UpdatedOn = time.Now().Format(time.RFC3339)
	}
	pause := "0"
	if state.PauseRequested {
		pause = "1"
	}
	pipe := rdb.TxPipeline()
	pipe.HSet(ctx, key, map[string]interface{}{
		"filePath":       state.FilePath,
		"status":         state.Status,
		"lastLineNo":     strconv.FormatInt(state.LastLineNo, 10),
		"publishedCount": strconv.FormatInt(state.PublishedCount, 10),
		"skippedCount":   strconv.FormatInt(state.SkippedCount, 10),
		"updatedOn":      state.UpdatedOn,
		"pauseRequested": pause,
	})
	pipe.Expire(ctx, key, JobKeyTTL)
	_, err := pipe.Exec(ctx)
	if err != nil {
		return fmt.Errorf("redis save csvfallback job: %w", err)
	}
	return nil
}

// RequestPause marks the job for cooperative pause (API or ops).
func RequestPause(ctx context.Context, rdb *goredis.Client, jobName string) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	key := jobRedisKey(jobName)
	pipe := rdb.TxPipeline()
	pipe.HSet(ctx, key, "pauseRequested", "1", "updatedOn", time.Now().Format(time.RFC3339))
	pipe.Expire(ctx, key, JobKeyTTL)
	_, err := pipe.Exec(ctx)
	if err != nil {
		return fmt.Errorf("redis request csvfallback pause: %w", err)
	}
	return nil
}

// IsPauseRequested reports whether the running publisher should stop.
func IsPauseRequested(ctx context.Context, rdb *goredis.Client, jobName string) (bool, error) {
	if rdb == nil {
		return false, fmt.Errorf("redis client not initialized")
	}
	val, err := rdb.HGet(ctx, jobRedisKey(jobName), "pauseRequested").Result()
	if err == goredis.Nil {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("redis hget pauseRequested: %w", err)
	}
	return val == "1" || strings.EqualFold(val, "true"), nil
}

// TryAcquireRunLock SET NXs a short-lived run lock so two tasks cannot publish the same job.
func TryAcquireRunLock(ctx context.Context, rdb *goredis.Client, jobName string) (bool, error) {
	if rdb == nil {
		return false, fmt.Errorf("redis client not initialized")
	}
	ok, err := rdb.SetNX(ctx, runLockKey(jobName), "1", runLockTTL).Result()
	if err != nil {
		return false, fmt.Errorf("redis setnx csvfallback runlock: %w", err)
	}
	return ok, nil
}

// RefreshRunLock extends the run lock TTL while publishing.
func RefreshRunLock(ctx context.Context, rdb *goredis.Client, jobName string) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	return rdb.Expire(ctx, runLockKey(jobName), runLockTTL).Err()
}

// ReleaseRunLock drops the run lock after DONE/PAUSED/FAILED.
func ReleaseRunLock(ctx context.Context, rdb *goredis.Client, jobName string) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	return rdb.Del(ctx, runLockKey(jobName)).Err()
}
