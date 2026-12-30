package csvfallback

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
)

// ErrRunLockNotOwned means SaveJobStateIfOwner refused to write because this
// publisher no longer holds the run lock. Callers must not treat this as a
// reason to force-write FAILED and rewind lastLineNo.
var ErrRunLockNotOwned = errors.New("csvfallback run lock not owned")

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
	JobName        string // Response name for a newly started job, including isolated dry runs.
	FilePath       string
	S3Key          string
	Bucket         string
	Lane           string
	Status         string
	RunID          string
	LastLineNo     int64
	PublishedCount int64
	SkippedCount   int64
	UpdatedOn      string
	PauseRequested bool
}

const (
	// RunLockTTL must outlive one SQS SendMessageBatch under load; publishers
	// refresh inside each SQS chunk, after Redis cursor advances, and on a
	// heartbeat while building RR-heavy batches (see publish.go).
	// Scale-in safety: after this TTL without refresh, another task may resume.
	RunLockTTL = 2 * time.Minute
)

// RefuseDoneRestart is true when a DONE job would silently no-op under resume=true.
func RefuseDoneRestart(status string, resume bool) bool {
	return resume && strings.EqualFold(strings.TrimSpace(status), JobStatusDone)
}

// Token-owned lock scripts so a stale publisher cannot refresh/delete a newer owner's lock.
const renewRunLockLua = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`

const releaseRunLockLua = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`

var renewRunLockScript = goredis.NewScript(renewRunLockLua)
var releaseRunLockScript = goredis.NewScript(releaseRunLockLua)

// redisHashTag is the Redis Cluster slot tag for one job. SanitizeJobName
// strips braces, so both keys hash on the whole job name.
func redisHashTag(jobName string) string {
	return "{" + SanitizeJobName(jobName) + "}"
}

func jobRedisKey(jobName string) string {
	return "csvfallback:" + redisHashTag(jobName) + ":job"
}

func runLockKey(jobName string) string {
	return "csvfallback:" + redisHashTag(jobName) + ":runlock"
}

// JobRedisKeys returns the job hash and run lock. SaveJobStateIfOwner EVAL
// touches both, so they share one hash tag and stay on one cluster slot.
func JobRedisKeys(jobName string) (jobKey, lockKey string) {
	return jobRedisKey(jobName), runLockKey(jobName)
}

// LoadJobState reads the job hash. Missing key returns zero state.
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
	state.S3Key = vals["s3Key"]
	state.Bucket = vals["bucket"]
	state.Lane = vals["lane"]
	state.Status = vals["status"]
	state.RunID = vals["runId"]
	state.UpdatedOn = vals["updatedOn"]
	state.LastLineNo, _ = strconv.ParseInt(vals["lastLineNo"], 10, 64)
	state.PublishedCount, _ = strconv.ParseInt(vals["publishedCount"], 10, 64)
	state.SkippedCount, _ = strconv.ParseInt(vals["skippedCount"], 10, 64)
	state.PauseRequested = vals["pauseRequested"] == "1" || strings.EqualFold(vals["pauseRequested"], "true")
	return state, nil
}

// saveJobFields is the HSET map shared by SaveJobState and SaveJobStateIfOwner.
func saveJobFields(state JobState) map[string]interface{} {
	if strings.TrimSpace(state.UpdatedOn) == "" {
		state.UpdatedOn = time.Now().Format(time.RFC3339)
	}
	return map[string]interface{}{
		"filePath":       state.FilePath,
		"s3Key":          state.S3Key,
		"bucket":         state.Bucket,
		"lane":           state.Lane,
		"status":         state.Status,
		"runId":          state.RunID,
		"lastLineNo":     strconv.FormatInt(state.LastLineNo, 10),
		"publishedCount": strconv.FormatInt(state.PublishedCount, 10),
		"skippedCount":   strconv.FormatInt(state.SkippedCount, 10),
		"updatedOn":      state.UpdatedOn,
	}
}

// SaveJobState writes progress fields and refreshes TTL.
// It never touches pauseRequested — RequestPause / ClearPauseRequested own that field
// so a concurrent pause cannot be overwritten by a stale in-memory false.
// Prefer SaveJobStateIfOwner when a runlock token is held so a stolen lock cannot
// rewind lastLineNo.
func SaveJobState(ctx context.Context, rdb *goredis.Client, jobName string, state JobState) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	key := jobRedisKey(jobName)
	fields := saveJobFields(state)
	pipe := rdb.TxPipeline()
	pipe.HSet(ctx, key, fields)
	pipe.Expire(ctx, key, JobKeyTTL)
	_, err := pipe.Exec(ctx)
	if err != nil {
		return fmt.Errorf("redis save csvfallback job: %w", err)
	}
	return nil
}

// Token-owned job save: only HSET when runlock still equals token.
// ARGV[1]=token, ARGV[2..n-1]=field/value pairs, ARGV[n]=PEXPIRE ms.
const saveJobIfOwnerLua = `
if redis.call("GET", KEYS[1]) ~= ARGV[1] then
  return 0
end
local i = 2
while i < #ARGV do
  redis.call("HSET", KEYS[2], ARGV[i], ARGV[i + 1])
  i = i + 2
end
redis.call("PEXPIRE", KEYS[2], ARGV[#ARGV])
return 1
`

var saveJobIfOwnerScript = goredis.NewScript(saveJobIfOwnerLua)

// SaveJobStateIfOwner writes job progress only while token still owns the runlock.
// Returns ErrRunLockNotOwned when the lock was lost/stolen (no write). Blank token
// falls back to SaveJobState (dry-run / tests without a lock).
func SaveJobStateIfOwner(ctx context.Context, rdb *goredis.Client, jobName, token string, state JobState) error {
	if strings.TrimSpace(token) == "" {
		return SaveJobState(ctx, rdb, jobName, state)
	}
	return saveJobStateWithLock(ctx, rdb, jobName, token, saveJobFields(state))
}

func saveStartedJob(ctx context.Context, rdb *goredis.Client, jobName, token string, state JobState) error {
	fields := saveJobFields(state)
	fields["pauseRequested"] = "0"
	return saveJobStateWithLock(ctx, rdb, jobName, token, fields)
}

func saveJobStateWithLock(ctx context.Context, rdb *goredis.Client, jobName, token string, fields map[string]interface{}) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	// ARGV: token, field1, val1, field2, val2, ..., pexpire_ms
	argv := make([]interface{}, 0, 2+len(fields)*2)
	argv = append(argv, token)
	for k, v := range fields {
		argv = append(argv, k, v)
	}
	argv = append(argv, JobKeyTTL.Milliseconds())
	result, err := saveJobIfOwnerScript.Run(
		ctx,
		rdb,
		[]string{runLockKey(jobName), jobRedisKey(jobName)},
		argv...,
	).Int()
	if err != nil {
		return fmt.Errorf("redis save csvfallback job if owner: %w", err)
	}
	if result != 1 {
		return ErrRunLockNotOwned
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

// ClearPauseRequested clears the cooperative pause flag after it has been honored (or on start).
func ClearPauseRequested(ctx context.Context, rdb *goredis.Client, jobName string) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	key := jobRedisKey(jobName)
	pipe := rdb.TxPipeline()
	pipe.HSet(ctx, key, "pauseRequested", "0", "updatedOn", time.Now().Format(time.RFC3339))
	pipe.Expire(ctx, key, JobKeyTTL)
	_, err := pipe.Exec(ctx)
	if err != nil {
		return fmt.Errorf("redis clear csvfallback pause: %w", err)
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

// TryAcquireRunLock SET NXs a short-lived token-owned run lock so two tasks cannot publish the same job.
// Caller must pass the returned token to RefreshRunLock / ReleaseRunLock.
func TryAcquireRunLock(ctx context.Context, rdb *goredis.Client, jobName string) (token string, ok bool, err error) {
	if rdb == nil {
		return "", false, fmt.Errorf("redis client not initialized")
	}
	token = uuid.NewString()
	ok, err = rdb.SetNX(ctx, runLockKey(jobName), token, RunLockTTL).Result()
	if err != nil {
		return "", false, fmt.Errorf("redis setnx csvfallback runlock: %w", err)
	}
	if !ok {
		return "", false, nil
	}
	return token, true, nil
}

// RefreshRunLock extends the run lock TTL only when token still owns the lock.
func RefreshRunLock(ctx context.Context, rdb *goredis.Client, jobName, token string) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("csvfallback run lock token is required")
	}
	result, err := renewRunLockScript.Run(ctx, rdb, []string{runLockKey(jobName)}, token, RunLockTTL.Milliseconds()).Int()
	if err != nil {
		return fmt.Errorf("redis refresh csvfallback runlock: %w", err)
	}
	if result != 1 {
		return fmt.Errorf("csvfallback run lock lost or stolen")
	}
	return nil
}

// ReleaseRunLock drops the run lock only when token still owns it.
func ReleaseRunLock(ctx context.Context, rdb *goredis.Client, jobName, token string) error {
	if rdb == nil {
		return fmt.Errorf("redis client not initialized")
	}
	if strings.TrimSpace(token) == "" {
		return nil
	}
	_, err := releaseRunLockScript.Run(ctx, rdb, []string{runLockKey(jobName)}, token).Result()
	if err != nil {
		return fmt.Errorf("redis release csvfallback runlock: %w", err)
	}
	return nil
}
