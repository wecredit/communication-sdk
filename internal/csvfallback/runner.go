package csvfallback

import (
	"context"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	internalredis "github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/sdk/queue"
	"github.com/wecredit/communication-sdk/sdk/utils"
)

// StartRequest is the admin/API payload to begin or resume a publish job.
type StartRequest struct {
	JobName string `json:"jobName"`
	CSVPath string `json:"csvPath"`
	S3Key   string `json:"s3Key"`
	Bucket  string `json:"bucket"`
	DryRun  bool   `json:"dryRun"`
	// Resume defaults to true when nil (continue from Redis lastLineNo).
	Resume *bool  `json:"resume"`
	Batch  int    `json:"batch"`
	Client string `json:"client"`
	// Lane selects client/channel/schema/queue (default wecredit-whatsapp).
	Lane string `json:"lane"`
	// ReplaceUpload is set by multipart when a new CSV was just written for this jobName.
	// A replacement starts from line zero even when resume=true.
	ReplaceUpload bool `json:"-"`
	// ObjectStore optional override (tests); production uses queue.S3Client.
	ObjectStore ObjectStore `json:"-"`
}

func (r StartRequest) resumeOrDefault() bool {
	if r.Resume == nil {
		return true
	}
	return *r.Resume
}

const dryRunJobPrefix = "dry-run-"

// StartJob validates inputs, acquires the run lock, and runs RunPublish in a background goroutine.
// Row source priority: s3Key → multipart/local csvPath → Redis s3Key → Redis filePath.
func StartJob(ctx context.Context, req StartRequest) (JobState, error) {
	var state JobState
	jobName, err := ValidateJobName(req.JobName)
	if err != nil {
		return state, err
	}
	req.JobName = jobName
	if strings.HasPrefix(jobName, dryRunJobPrefix) {
		return state, fmt.Errorf("job names starting with %s are reserved for dry-run results", dryRunJobPrefix)
	}

	rdb := internalredis.RDB
	if rdb == nil {
		return state, fmt.Errorf("redis client not initialized")
	}

	stateName := jobName
	if req.DryRun {
		stateName = dryRunJobPrefix + NewRunID()
	}
	lockToken, acquired, err := TryAcquireRunLock(ctx, rdb, stateName)
	if err != nil {
		return state, err
	}
	if !acquired {
		return state, fmt.Errorf("job %s is already running", jobName)
	}
	started := false
	defer func() {
		if !started {
			_ = ReleaseRunLock(context.Background(), rdb, stateName, lockToken)
		}
	}()

	existing, err := LoadJobState(ctx, rdb, jobName)
	if err != nil {
		return state, err
	}

	lane, err := ResolveStartLane(req.Lane, StoredJobLane(existing))
	if err != nil {
		return state, err
	}
	req.Lane = lane.ID

	s3Key := strings.TrimSpace(req.S3Key)
	bucket := strings.TrimSpace(req.Bucket)
	csvPath := strings.TrimSpace(req.CSVPath)

	switch {
	case s3Key != "":
		if bucket == "" && s3Key == existing.S3Key {
			bucket = existing.Bucket
		}
		if err := ValidateAllowedS3Key(lane, req.JobName, s3Key); err != nil {
			return state, err
		}
		if bucket == "" {
			bucket = FallbackS3Bucket()
		}
		if bucket == "" {
			return state, fmt.Errorf("%s is required for s3Key", S3BucketEnvName)
		}
	case csvPath != "":
		resolvedPath, resolveErr := ResolveAllowedCSVPath(csvPath)
		if resolveErr != nil {
			return state, resolveErr
		}
		csvPath = resolvedPath
	case strings.TrimSpace(existing.S3Key) != "":
		s3Key = strings.TrimSpace(existing.S3Key)
		bucket = strings.TrimSpace(existing.Bucket)
		if bucket == "" {
			bucket = FallbackS3Bucket()
		}
		if err := ValidateAllowedS3Key(lane, req.JobName, s3Key); err != nil {
			return state, err
		}
		if bucket == "" {
			return state, fmt.Errorf("%s is required for s3Key", S3BucketEnvName)
		}
	case strings.TrimSpace(existing.FilePath) != "":
		resolvedPath, resolveErr := ResolveAllowedCSVPath(existing.FilePath)
		if resolveErr != nil {
			return state, resolveErr
		}
		csvPath = resolvedPath
	default:
		return state, fmt.Errorf("s3Key or csvPath is required (or resume a job that already has one in Redis)")
	}

	client := strings.TrimSpace(req.Client)
	if client == "" {
		client = lane.Client
	}
	if !strings.EqualFold(client, lane.Client) {
		return state, fmt.Errorf("lane %s requires client=%s", lane.ID, lane.Client)
	}

	// Compare the source while the stored state still points at the previous file.
	replaced := StoredJobLane(existing) != "" && (req.ReplaceUpload ||
		(s3Key != "" && (s3Key != existing.S3Key ||
			(existing.Bucket != "" && bucket != existing.Bucket))) ||
		(csvPath != "" && (existing.S3Key != "" || !SameCSVFile(existing.FilePath, csvPath))))
	resume := req.resumeOrDefault() && !replaced && !req.DryRun
	if RefuseDoneRestart(existing.Status, resume) {
		return existing, fmt.Errorf(
			"job %s is DONE; set resume=false to restart from line 0 (or re-upload), or use a new jobName",
			req.JobName,
		)
	}

	queueURL := lane.QueueURL()
	if !req.DryRun && strings.TrimSpace(queueURL) == "" {
		return state, fmt.Errorf("%s is required", lane.QueueURLEnvName())
	}
	if !req.DryRun && queue.SQSClient == nil {
		return state, fmt.Errorf("SQS client is not initialized")
	}

	store := req.ObjectStore
	if store == nil && s3Key != "" {
		if queue.S3Client == nil {
			return state, fmt.Errorf("s3 client not initialized")
		}
		store = S3ObjectStore{Client: queue.S3Client}
	}

	state = existing
	state.JobName = stateName
	state.FilePath = StoreableCSVPath(csvPath)
	state.S3Key = s3Key
	state.Bucket = bucket
	state.Lane = lane.ID
	state.Status = JobStatusRunning
	state.UpdatedOn = time.Now().Format(time.RFC3339)
	if !resume {
		state.LastLineNo = 0
		state.PublishedCount = 0
		state.SkippedCount = 0
		state.RunID = NewRunID()
	} else if strings.TrimSpace(state.RunID) == "" {
		state.RunID = NewRunID()
	}
	if err := saveStartedJob(ctx, rdb, stateName, lockToken, state); err != nil {
		return state, err
	}
	state.PauseRequested = false

	opts := PublishOptions{
		CSVPath:      csvPath,
		S3Bucket:     bucket,
		S3Key:        s3Key,
		JobName:      stateName,
		QueueURL:     queueURL,
		DryRun:       req.DryRun,
		Resume:       resume,
		BatchSize:    ClampBatchSize(req.Batch),
		Client:       client,
		Lane:         lane,
		SQS:          queue.SQSClient,
		Redis:        rdb,
		RunLockToken: lockToken,
		RunID:        state.RunID,
		ObjectStore:  store,
	}

	started = true
	go func() {
		defer func() {
			_ = ReleaseRunLock(context.Background(), rdb, stateName, lockToken)
		}()
		result, runErr := RunPublish(context.Background(), opts)
		if runErr != nil {
			utils.Error(fmt.Errorf("csvfallback job=%s failed: %w", stateName, runErr))
			return
		}
		utils.Info(fmt.Sprintf(
			"csvfallback job=%s status=%s published=%d skipped=%d lastLine=%d dryRun=%v s3=%v",
			result.JobName, result.Status, result.PublishedCount, result.SkippedCount, result.LastLineNo, req.DryRun, s3Key != "",
		))
	}()

	return state, nil
}

// PauseJob requests a cooperative pause; the publisher stops after the current batch.
// A job recorded under another lane is refused before the pause flag is written.
func PauseJob(ctx context.Context, rdb *goredis.Client, jobName, laneID string) (JobState, error) {
	jobName, err := ValidateJobName(jobName)
	if err != nil {
		return JobState{}, err
	}
	existing, err := LoadJobState(ctx, rdb, jobName)
	if err != nil {
		return JobState{}, err
	}
	if err := EnsureJobLane(existing, laneID); err != nil {
		return JobState{}, err
	}
	if err := RequestPause(ctx, rdb, jobName); err != nil {
		return JobState{}, err
	}
	return LoadJobState(ctx, rdb, jobName)
}

// GetJob returns Redis job state (zero values if never started). A job
// recorded under another lane is refused.
func GetJob(ctx context.Context, rdb *goredis.Client, jobName, laneID string) (JobState, error) {
	jobName, err := ValidateJobName(jobName)
	if err != nil {
		return JobState{}, err
	}
	state, err := LoadJobState(ctx, rdb, jobName)
	if err != nil {
		return JobState{}, err
	}
	if err := EnsureJobLane(state, laneID); err != nil {
		return JobState{}, err
	}
	return state, nil
}
