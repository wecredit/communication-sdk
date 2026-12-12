package csvfallback

import (
	"context"
	"fmt"
	"os"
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
	DryRun  bool   `json:"dryRun"`
	// Resume defaults to true when nil (continue from Redis lastLineNo).
	Resume *bool `json:"resume"`
	Batch  int   `json:"batch"`
	Client string `json:"client"`
}

func (r StartRequest) resumeOrDefault() bool {
	if r.Resume == nil {
		return true
	}
	return *r.Resume
}

// StartJob validates inputs, acquires the run lock, and runs RunPublish in a background goroutine.
// Returns the accepted job state (status RUNNING unless dry-run finishes sync — dry-run still async).
func StartJob(ctx context.Context, req StartRequest) (JobState, error) {
	var state JobState
	jobName, err := ValidateJobName(req.JobName)
	if err != nil {
		return state, err
	}
	req.JobName = jobName
	csvPath := strings.TrimSpace(req.CSVPath)
	if csvPath == "" {
		existing, loadErr := LoadJobState(ctx, internalredis.RDB, req.JobName)
		if loadErr != nil {
			return state, loadErr
		}
		csvPath = strings.TrimSpace(existing.FilePath)
	}
	if csvPath == "" {
		return state, fmt.Errorf("csvPath is required")
	}
	if _, err := os.Stat(csvPath); err != nil {
		return state, fmt.Errorf("csvPath not readable on this SDK task: %w", err)
	}

	client := strings.TrimSpace(req.Client)
	if client == "" {
		client = variables.WeCredit
	}
	if !strings.EqualFold(client, variables.WeCredit) {
		return state, fmt.Errorf("only client=wecredit is supported for csv whatsapp fallback")
	}

	rdb := internalredis.RDB
	if rdb == nil {
		return state, fmt.Errorf("redis client not initialized")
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

	state, err = LoadJobState(ctx, rdb, req.JobName)
	if err != nil {
		_ = ReleaseRunLock(ctx, rdb, req.JobName, lockToken)
		return state, err
	}
	state.FilePath = csvPath
	state.Status = JobStatusRunning
	state.UpdatedOn = time.Now().Format(time.RFC3339)
	if !req.DryRun {
		if err := SaveJobState(ctx, rdb, req.JobName, state); err != nil {
			_ = ReleaseRunLock(ctx, rdb, req.JobName, lockToken)
			return state, err
		}
		if err := ClearPauseRequested(ctx, rdb, req.JobName); err != nil {
			_ = ReleaseRunLock(ctx, rdb, req.JobName, lockToken)
			return state, err
		}
		state.PauseRequested = false
	}

	opts := PublishOptions{
		CSVPath:      csvPath,
		JobName:      req.JobName,
		QueueURL:     queueURL,
		DryRun:       req.DryRun,
		Resume:       req.resumeOrDefault(),
		BatchSize:    req.Batch,
		Client:       client,
		SQS:          queue.SQSClient,
		Redis:        rdb,
		RunLockToken: lockToken,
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
			"csvfallback job=%s status=%s published=%d skipped=%d lastLine=%d dryRun=%v",
			result.JobName, result.Status, result.PublishedCount, result.SkippedCount, result.LastLineNo, req.DryRun,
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
