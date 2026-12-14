package csvfallback

import (
	"context"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/wecredit/communication-sdk/config"
	internalredis "github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/sdk/queue"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// StartRequest is the admin/API payload to begin or resume a publish job.
type StartRequest struct {
	JobName string `json:"jobName"`
	CSVPath string `json:"csvPath"`
	S3Key   string `json:"s3Key"`
	Bucket  string `json:"bucket"`
	DryRun  bool   `json:"dryRun"`
	// Resume defaults to true when nil (continue from Redis lastLineNo).
	Resume *bool `json:"resume"`
	Batch  int   `json:"batch"`
	Client string `json:"client"`
	// ReplaceUpload is set by multipart when a new CSV was just written for this jobName.
	// When true and Redis status is DONE, resume defaults to false so the new file is published.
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

// StartJob validates inputs, acquires the run lock, and runs RunPublish in a background goroutine.
// Row source priority: s3Key → multipart/local csvPath → Redis s3Key → Redis filePath.
func StartJob(ctx context.Context, req StartRequest) (JobState, error) {
	var state JobState
	jobName, err := ValidateJobName(req.JobName)
	if err != nil {
		return state, err
	}
	req.JobName = jobName

	rdb := internalredis.RDB
	if rdb == nil {
		return state, fmt.Errorf("redis client not initialized")
	}

	existing, err := LoadJobState(ctx, rdb, req.JobName)
	if err != nil {
		return state, err
	}

	s3Key := strings.TrimSpace(req.S3Key)
	bucket := strings.TrimSpace(req.Bucket)
	csvPath := strings.TrimSpace(req.CSVPath)

	switch {
	case s3Key != "":
		if err := ValidateAllowedS3Key(req.JobName, s3Key); err != nil {
			return state, err
		}
		if bucket == "" {
			bucket = FallbackS3Bucket()
		}
		if bucket == "" {
			return state, fmt.Errorf("CSV_WHATSAPP_FALLBACK_S3_BUCKET is required for s3Key")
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
		if err := ValidateAllowedS3Key(req.JobName, s3Key); err != nil {
			return state, err
		}
		if bucket == "" {
			return state, fmt.Errorf("CSV_WHATSAPP_FALLBACK_S3_BUCKET is required for s3Key")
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
		client = variables.WeCredit
	}
	if !strings.EqualFold(client, variables.WeCredit) {
		return state, fmt.Errorf("only client=wecredit is supported for csv whatsapp fallback")
	}

	resume := req.resumeOrDefault()
	if req.ReplaceUpload && req.Resume == nil && strings.EqualFold(existing.Status, JobStatusDone) {
		resume = false
	}
	if RefuseDoneRestart(existing.Status, resume) {
		return existing, fmt.Errorf(
			"job %s is DONE; set resume=false to restart from line 0 (or re-upload), or use a new jobName",
			req.JobName,
		)
	}

	lockToken, acquired, err := TryAcquireRunLock(ctx, rdb, req.JobName)
	if err != nil {
		return state, err
	}
	if !acquired {
		return state, fmt.Errorf("job %s is already running", req.JobName)
	}

	queueURL := config.Configs.AwsWeCreditCsvWhatsappQueueUrl
	if !req.DryRun && strings.TrimSpace(queueURL) == "" {
		_ = ReleaseRunLock(ctx, rdb, req.JobName, lockToken)
		return state, fmt.Errorf("AWS_WECREDIT_CSV_WHATSAPP_QUEUE_URL is required")
	}
	if !req.DryRun && queue.SQSClient == nil {
		_ = ReleaseRunLock(ctx, rdb, req.JobName, lockToken)
		return state, fmt.Errorf("SQS client is not initialized")
	}

	store := req.ObjectStore
	if store == nil && s3Key != "" {
		if queue.S3Client == nil {
			_ = ReleaseRunLock(ctx, rdb, req.JobName, lockToken)
			return state, fmt.Errorf("s3 client not initialized")
		}
		store = S3ObjectStore{Client: queue.S3Client}
	}

	state = existing
	if csvPath != "" {
		state.FilePath = StoreableCSVPath(csvPath)
	}
	if s3Key != "" {
		state.S3Key = s3Key
		state.Bucket = bucket
	}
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
	if err := SaveJobState(ctx, rdb, req.JobName, state); err != nil {
		_ = ReleaseRunLock(ctx, rdb, req.JobName, lockToken)
		return state, err
	}
	if err := ClearPauseRequested(ctx, rdb, req.JobName); err != nil {
		_ = ReleaseRunLock(ctx, rdb, req.JobName, lockToken)
		return state, err
	}
	state.PauseRequested = false

	opts := PublishOptions{
		CSVPath:      csvPath,
		S3Bucket:     bucket,
		S3Key:        s3Key,
		JobName:      req.JobName,
		QueueURL:     queueURL,
		DryRun:       req.DryRun,
		Resume:       resume,
		BatchSize:    ClampBatchSize(req.Batch),
		Client:       client,
		SQS:          queue.SQSClient,
		Redis:        rdb,
		RunLockToken: lockToken,
		RunID:        state.RunID,
		ObjectStore:  store,
	}

	go func() {
		defer func() {
			_ = ReleaseRunLock(context.Background(), rdb, req.JobName, lockToken)
		}()
		result, runErr := RunPublish(context.Background(), opts)
		if runErr != nil {
			utils.Error(fmt.Errorf("csvfallback job=%s failed: %w", req.JobName, runErr))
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
func PauseJob(ctx context.Context, rdb *goredis.Client, jobName string) (JobState, error) {
	jobName, err := ValidateJobName(jobName)
	if err != nil {
		return JobState{}, err
	}
	if err := RequestPause(ctx, rdb, jobName); err != nil {
		return JobState{}, err
	}
	return LoadJobState(ctx, rdb, jobName)
}

// GetJob returns Redis job state (zero values if never started).
func GetJob(ctx context.Context, rdb *goredis.Client, jobName string) (JobState, error) {
	jobName, err := ValidateJobName(jobName)
	if err != nil {
		return JobState{}, err
	}
	return LoadJobState(ctx, rdb, jobName)
}
