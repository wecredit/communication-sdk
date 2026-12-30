package csvfallback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sqs"
	goredis "github.com/redis/go-redis/v9"
	internalredis "github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	sdkServices "github.com/wecredit/communication-sdk/sdk/services"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// errFatalCatalog aborts publish instead of skipping every row to DONE.
var errFatalCatalog = errors.New("csvfallback catalog unavailable")

func wrapFatalCatalog(err error) error {
	if err == nil {
		return errFatalCatalog
	}
	return fmt.Errorf("%w: %v", errFatalCatalog, err)
}

// IsFatalCatalogError reports catalog/cache failures that must fail the job.
func IsFatalCatalogError(err error) bool {
	return errors.Is(err, errFatalCatalog)
}

func isRunLockLost(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrRunLockNotOwned) ||
		strings.Contains(err.Error(), "run lock lost or stolen")
}

const (
	// MaxBatchSize is the default and upper bound for publish batches so one flush
	// cannot starve run-lock refresh under SQS latency (lock also refreshes around flush).
	MaxBatchSize      = 2000
	defaultBatchSize  = MaxBatchSize
	defaultBatchDelay = 500 * time.Millisecond
	sqsBatchSize      = 10
	// sqsSendConcurrency is how many SendMessageBatch calls run in parallel per flush.
	// One publisher / runlock still owns the job; only SQS RTT is overlapped.
	sqsSendConcurrency = 16
	istSendCutoffHour  = 20
	// lockHeartbeatEvery is shared by StreamRows heartbeats and SQS-flush heartbeats.
	lockHeartbeatEvery = 25 * time.Second
)

// ClampBatchSize applies default / max bounds for publish batches.
func ClampBatchSize(n int) int {
	if n < 1 {
		return defaultBatchSize
	}
	if n > MaxBatchSize {
		return MaxBatchSize
	}
	return n
}

// istLocation is loaded once; used for the 20:00 WeCredit WA publish cutoff.
var istLocation = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		return time.FixedZone("IST", 5*3600+30*60)
	}
	return loc
}()

// PublishOptions configures the CSV → SQS publisher.
type PublishOptions struct {
	CSVPath      string
	S3Bucket     string
	S3Key        string
	JobName      string
	QueueURL     string
	DryRun       bool
	Resume       bool
	BatchSize    int
	BatchDelay   time.Duration
	Client       string
	Lane         Lane
	SQS          *sqs.SQS
	Redis        *goredis.Client
	Now          func() time.Time
	RunLockToken string
	RunID        string
	// ObjectStore streams S3 when S3Key is set (nil → queue.S3Client wrapper at StartJob).
	ObjectStore ObjectStore
	// OpenCSV overrides local/S3 open (tests).
	OpenCSV func() (io.ReadCloser, error)
	// SQSConcurrency overrides parallel SendMessageBatch workers (tests / tuning).
	SQSConcurrency int
	// RRCounters holds process-local template RR state for this publish run.
	// Nil → allocated inside RunPublish (production).
	RRCounters *internalredis.LocalWhatsappTemplateCounters
}

// PublishResult summarizes one CLI run.
type PublishResult struct {
	JobName        string
	Status         string
	PublishedCount int64
	SkippedCount   int64
	LastLineNo     int64
}

// RunPublish streams the CSV, allocates templates, and publishes SQS batches.
func RunPublish(ctx context.Context, opts PublishOptions) (PublishResult, error) {
	var out PublishResult
	if strings.TrimSpace(opts.JobName) == "" {
		return out, fmt.Errorf("job name is required")
	}
	opts.JobName = SanitizeJobName(opts.JobName)
	out.JobName = opts.JobName
	if strings.TrimSpace(opts.CSVPath) == "" && strings.TrimSpace(opts.S3Key) == "" {
		return out, fmt.Errorf("csv path or s3Key is required")
	}
	opts.BatchSize = ClampBatchSize(opts.BatchSize)
	if opts.BatchDelay <= 0 {
		opts.BatchDelay = defaultBatchDelay
	}
	if opts.Lane.ID == "" {
		opts.Lane = MustLane(LaneWeCreditWhatsapp)
	}
	if opts.Client == "" {
		opts.Client = opts.Lane.Client
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.DryRun && !strings.HasPrefix(opts.JobName, dryRunJobPrefix) {
		// Direct dry runs return a summary and cannot update a live job.
		opts.Redis = nil
	} else if opts.Redis == nil && !opts.DryRun {
		opts.Redis = internalredis.RDB
	}

	var state JobState
	if opts.Redis != nil {
		loaded, loadErr := LoadJobState(ctx, opts.Redis, opts.JobName)
		if loadErr != nil {
			return out, loadErr
		}
		state = loaded
	}
	if strings.TrimSpace(state.Lane) == "" {
		state.Lane = opts.Lane.ID
	}
	afterLine := int64(0)
	runID := strings.TrimSpace(opts.RunID)
	if runID == "" {
		runID = strings.TrimSpace(state.RunID)
	}
	if opts.Resume {
		afterLine = state.LastLineNo
		out.PublishedCount = state.PublishedCount
		out.SkippedCount = state.SkippedCount
		// Replacement CSV must not reuse the previous file's cursor or EventId/sticky namespace.
		replacedLocal := strings.TrimSpace(opts.CSVPath) != "" &&
			strings.TrimSpace(state.FilePath) != "" &&
			!SameCSVFile(state.FilePath, opts.CSVPath)
		replacedS3 := strings.TrimSpace(opts.S3Key) != "" &&
			strings.TrimSpace(state.S3Key) != "" &&
			strings.TrimSpace(state.S3Key) != strings.TrimSpace(opts.S3Key)
		if replacedLocal || replacedS3 {
			afterLine = 0
			out.PublishedCount = 0
			out.SkippedCount = 0
			runID = NewRunID()
		}
	} else {
		afterLine = 0
		out.PublishedCount = 0
		out.SkippedCount = 0
		state.LastLineNo = 0
		state.PublishedCount = 0
		state.SkippedCount = 0
		if runID == "" {
			runID = NewRunID()
		}
	}
	if runID == "" {
		runID = NewRunID()
	}
	opts.RunID = runID
	state.RunID = runID
	// Seed cursor so an already-at-EOF resume cannot overwrite Redis with LastLineNo=0.
	out.LastLineNo = afterLine
	if strings.TrimSpace(opts.CSVPath) != "" {
		state.FilePath = StoreableCSVPath(opts.CSVPath)
	}
	if strings.TrimSpace(opts.S3Key) != "" {
		state.S3Key = strings.TrimSpace(opts.S3Key)
		state.Bucket = strings.TrimSpace(opts.S3Bucket)
		if state.Bucket == "" {
			state.Bucket = FallbackS3Bucket()
		}
	}
	state.Status = JobStatusRunning
	saveOwned := func(s JobState) error {
		if opts.Redis == nil {
			return nil
		}
		err := SaveJobStateIfOwner(ctx, opts.Redis, opts.JobName, opts.RunLockToken, s)
		if errors.Is(err, ErrRunLockNotOwned) {
			utils.Warn(fmt.Sprintf(
				"csvfallback skip job state save job=%s status=%s lastLineNo=%d (lock not owned)",
				opts.JobName, s.Status, s.LastLineNo,
			))
			return ErrRunLockNotOwned
		}
		return err
	}

	if err := saveOwned(state); err != nil && !errors.Is(err, ErrRunLockNotOwned) {
		return out, err
	}

	if !opts.DryRun && strings.TrimSpace(opts.QueueURL) == "" {
		return out, fmt.Errorf("%s is required (refuse publish when blank)", opts.Lane.QueueURLEnvName())
	}
	if !opts.DryRun && opts.SQS == nil {
		return out, fmt.Errorf("SQS client is not initialized")
	}

	openCSV := opts.OpenCSV
	if openCSV == nil {
		store := opts.ObjectStore
		openCSV = func() (io.ReadCloser, error) {
			return OpenCSVReader(store, opts.CSVPath, opts.S3Bucket, opts.S3Key)
		}
	}
	f, err := openCSV()
	if err != nil {
		state.Status = JobStatusFailed
		state.LastLineNo = out.LastLineNo
		state.PublishedCount = out.PublishedCount
		state.SkippedCount = out.SkippedCount
		state.UpdatedOn = opts.Now().Format(time.RFC3339)
		_ = saveOwned(state)
		out.Status = JobStatusFailed
		return out, err
	}
	defer f.Close()

	if pastLaneCutoff(opts.Lane, opts.Now()) && !opts.DryRun {
		state.Status = JobStatusPaused
		state.LastLineNo = afterLine
		state.PublishedCount = out.PublishedCount
		state.SkippedCount = out.SkippedCount
		state.UpdatedOn = opts.Now().Format(time.RFC3339)
		_ = saveOwned(state)
		if opts.Redis != nil {
			_ = ClearPauseRequested(ctx, opts.Redis, opts.JobName)
		}
		out.Status = JobStatusPaused
		out.LastLineNo = afterLine
		return out, nil
	}

	catalogCache := map[string][]internalredis.WhatsappTemplateCatalogEntry{}
	rrCounters := opts.RRCounters
	if rrCounters == nil {
		rrCounters = &internalredis.LocalWhatsappTemplateCounters{}
	}
	opts.RRCounters = rrCounters
	sqsConcurrency := opts.SQSConcurrency
	if sqsConcurrency < 1 {
		sqsConcurrency = sqsSendConcurrency
	}
	batch := make([]sdkModels.CommApiRequestBody, 0, opts.BatchSize)
	var batchMaxLine int64
	var skippedInBatch int64

	markPaused := func() {
		state.Status = JobStatusPaused
		state.LastLineNo = out.LastLineNo
		state.PublishedCount = out.PublishedCount
		state.SkippedCount = out.SkippedCount
		state.UpdatedOn = opts.Now().Format(time.RFC3339)
		_ = saveOwned(state)
		if opts.Redis != nil {
			_ = ClearPauseRequested(ctx, opts.Redis, opts.JobName)
		}
		out.Status = JobStatusPaused
	}

	markFailedLocal := func(cause error) (PublishResult, error) {
		state.Status = JobStatusFailed
		state.LastLineNo = out.LastLineNo
		state.PublishedCount = out.PublishedCount
		state.SkippedCount = out.SkippedCount
		state.UpdatedOn = opts.Now().Format(time.RFC3339)
		out.Status = JobStatusFailed
		// Never overwrite Redis after lock steal — that rewinds a successor's cursor.
		if !isRunLockLost(cause) {
			_ = saveOwned(state)
		}
		return out, cause
	}

	// Pause is cooperative at batch boundaries (lane IST cutoff or API pauseRequested).
	shouldPause := func() bool {
		if pastLaneCutoff(opts.Lane, opts.Now()) && !opts.DryRun {
			return true
		}
		if opts.Redis == nil {
			return false
		}
		pause, pauseErr := IsPauseRequested(ctx, opts.Redis, opts.JobName)
		if pauseErr != nil {
			utils.Warn(fmt.Sprintf("csvfallback pause check failed job=%s: %v", opts.JobName, pauseErr))
			return false
		}
		return pause
	}

	refreshLock := func() error {
		if opts.Redis == nil || opts.RunLockToken == "" {
			return nil
		}
		return RefreshRunLock(ctx, opts.Redis, opts.JobName, opts.RunLockToken)
	}

	// Heartbeat while building a batch (RR / catalog can take longer than RunLockTTL
	// before the first SQS flush). Without this, multi-task resume steals the lock
	// and the job fails with "run lock lost or stolen" at lastLineNo unchanged.
	lastLockRefresh := opts.Now()
	maybeRefreshLock := func() error {
		if opts.Now().Sub(lastLockRefresh) < lockHeartbeatEvery {
			return nil
		}
		if err := refreshLock(); err != nil {
			return err
		}
		lastLockRefresh = opts.Now()
		return nil
	}

	flush := func() error {
		if len(batch) == 0 && skippedInBatch == 0 {
			return nil
		}
		// Cutoff / API pause must win before any publish — including the final partial batch.
		if shouldPause() {
			batch = batch[:0]
			skippedInBatch = 0
			return errPaused
		}
		if opts.DryRun {
			out.PublishedCount += int64(len(batch))
			out.SkippedCount += skippedInBatch
			if batchMaxLine > out.LastLineNo {
				out.LastLineNo = batchMaxLine
			}
			state.LastLineNo = out.LastLineNo
			state.PublishedCount = out.PublishedCount
			state.SkippedCount = out.SkippedCount
			state.Status = JobStatusRunning
			state.UpdatedOn = opts.Now().Format(time.RFC3339)
			if err := saveOwned(state); err != nil && !errors.Is(err, ErrRunLockNotOwned) {
				return err
			}
			batch = batch[:0]
			skippedInBatch = 0
			return nil
		}
		if len(batch) > 0 {
			if err := refreshLock(); err != nil {
				return err
			}
			sent, sendErr := sendSQSBatches(opts.SQS, opts.QueueURL, batch, sqsConcurrency, refreshLock)
			if sent > 0 {
				maxSentLine := int64(0)
				for i := 0; i < sent; i++ {
					if batch[i].SourceRowId > maxSentLine {
						maxSentLine = batch[i].SourceRowId
					}
				}
				out.PublishedCount += int64(sent)
				if maxSentLine > out.LastLineNo {
					out.LastLineNo = maxSentLine
				}
				if sendErr == nil {
					out.SkippedCount += skippedInBatch
					if batchMaxLine > out.LastLineNo {
						out.LastLineNo = batchMaxLine
					}
				}
				state.LastLineNo = out.LastLineNo
				state.PublishedCount = out.PublishedCount
				state.SkippedCount = out.SkippedCount
				state.Status = JobStatusRunning
				state.UpdatedOn = opts.Now().Format(time.RFC3339)
				if saveErr := saveOwned(state); saveErr != nil && !errors.Is(saveErr, ErrRunLockNotOwned) {
					return saveErr
				}
			}
			if sendErr != nil {
				return sendErr
			}
		} else {
			out.SkippedCount += skippedInBatch
			if batchMaxLine > out.LastLineNo {
				out.LastLineNo = batchMaxLine
			}
			state.LastLineNo = out.LastLineNo
			state.PublishedCount = out.PublishedCount
			state.SkippedCount = out.SkippedCount
			state.Status = JobStatusRunning
			state.UpdatedOn = opts.Now().Format(time.RFC3339)
			if err := saveOwned(state); err != nil && !errors.Is(err, ErrRunLockNotOwned) {
				return err
			}
		}
		if err := refreshLock(); err != nil {
			return err
		}
		batch = batch[:0]
		skippedInBatch = 0
		time.Sleep(opts.BatchDelay)
		return nil
	}

	err = StreamRowsForSchema(f, afterLine, opts.Lane.Schema, func(row Row) error {
		if err := maybeRefreshLock(); err != nil {
			return err
		}
		if row.SkipReason != "" {
			utils.Warn(fmt.Sprintf("csvfallback skip line=%d reason=%s", row.LineNo, row.SkipReason))
			skippedInBatch++
			if row.LineNo > batchMaxLine {
				batchMaxLine = row.LineNo
			}
		} else {
			payload, buildErr := buildPayload(ctx, opts, row, catalogCache)
			if buildErr != nil {
				if IsFatalCatalogError(buildErr) {
					return buildErr
				}
				utils.Warn(fmt.Sprintf("csvfallback skip line=%d reason=%v", row.LineNo, buildErr))
				skippedInBatch++
				if row.LineNo > batchMaxLine {
					batchMaxLine = row.LineNo
				}
			} else {
				batch = append(batch, payload)
				if row.LineNo > batchMaxLine {
					batchMaxLine = row.LineNo
				}
			}
		}

		if len(batch)+int(skippedInBatch) < opts.BatchSize {
			return nil
		}
		if err := flush(); err != nil {
			return err
		}
		lastLockRefresh = opts.Now()
		if shouldPause() {
			return errPaused
		}
		return nil
	})
	if err == errPaused {
		markPaused()
		return out, nil
	}
	if err != nil {
		return markFailedLocal(err)
	}
	if shouldPause() {
		batch = batch[:0]
		skippedInBatch = 0
		markPaused()
		return out, nil
	}
	if err := flush(); err != nil {
		if err == errPaused {
			markPaused()
			return out, nil
		}
		return markFailedLocal(err)
	}

	state.Status = JobStatusDone
	state.LastLineNo = out.LastLineNo
	state.PublishedCount = out.PublishedCount
	state.SkippedCount = out.SkippedCount
	state.UpdatedOn = opts.Now().Format(time.RFC3339)
	if saveErr := saveOwned(state); saveErr != nil {
		if errors.Is(saveErr, ErrRunLockNotOwned) {
			// Successor owns the job; local DONE must not claim Redis.
			out.Status = JobStatusFailed
			return out, ErrRunLockNotOwned
		}
		return out, saveErr
	}
	out.Status = JobStatusDone
	return out, nil
}

var errPaused = fmt.Errorf("csvfallback paused (lane IST cutoff or API pause)")

func pastLaneCutoff(lane Lane, now time.Time) bool {
	hour := lane.CutoffHour
	if hour <= 0 {
		hour = istSendCutoffHour
	}
	return now.In(istLocation).Hour() >= hour
}

func pastWeCreditWhatsappCutoff(now time.Time) bool {
	return pastLaneCutoff(MustLane(LaneWeCreditWhatsapp), now)
}

// PastWeCreditWhatsappCutoff reports whether now is at/after the 20:00 IST publish stop.
func PastWeCreditWhatsappCutoff(now time.Time) bool {
	return pastWeCreditWhatsappCutoff(now)
}

// PastLaneCutoff reports whether now is at/after the lane publish stop hour IST.
func PastLaneCutoff(lane Lane, now time.Time) bool {
	return pastLaneCutoff(lane, now)
}

func buildPayload(
	ctx context.Context,
	opts PublishOptions,
	row Row,
	catalogCache map[string][]internalredis.WhatsappTemplateCatalogEntry,
) (sdkModels.CommApiRequestBody, error) {
	switch opts.Lane.Schema {
	case SchemaMarketingSMS:
		return buildMarketingSMSPayload(opts, row)
	case SchemaZapCash:
		return buildZapCashPayload(opts, row)
	default:
		return buildMarketingWAPayload(ctx, opts, row, catalogCache)
	}
}

func buildMarketingSMSPayload(opts PublishOptions, row Row) (sdkModels.CommApiRequestBody, error) {
	client := opts.Client
	if client == "" {
		client = opts.Lane.Client
	}
	vendor := strings.ToUpper(row.Vendor)
	if opts.Lane.ID == LaneTrustfinSMS && vendor != variables.PINNACLE {
		return sdkModels.CommApiRequestBody{}, fmt.Errorf("Trustfin SMS requires PINNACLE vendor")
	}
	payload := sdkModels.CommApiRequestBody{
		Client:                 client,
		Channel:                variables.SMS,
		ProcessName:            row.Process,
		Mobile:                 row.Phone,
		Source:                 Source,
		SourceRowId:            row.LineNo,
		EventId:                EventID(opts.JobName, opts.RunID, row.LineNo),
		IsPriority:             true,
		Vendor:                 vendor,
		TemplateReference:      row.TemplateReference,
		TemplateVariableValues: row.VariablesValue,
		PaymentLink:            firstNonEmpty(row.Link, row.PaymentLink),
		Base:                   row.Base,
		BatchId:                row.BatchId,
		UploadedBy:             row.UploadedBy,
		ScheduledAt:            row.ScheduledAt,
		CommId:                 sdkServices.GenerateCommID(client),
	}
	if !row.ScheduledAt.IsZero() {
		payload.CampaignDate = row.ScheduledAt.In(istLocation).Format("2006-01-02")
	} else {
		payload.CampaignDate = opts.Now().In(istLocation).Format("2006-01-02")
	}
	return payload, nil
}

// buildZapCashPayload maps a collection row onto the lane channel. The consumer
// resolves the template from Process + Stage, as on the nurture path.
func buildZapCashPayload(opts PublishOptions, row Row) (sdkModels.CommApiRequestBody, error) {
	client := opts.Client
	if client == "" {
		client = opts.Lane.Client
	}
	channel := strings.ToUpper(strings.TrimSpace(opts.Lane.Channel))
	paymentLink := firstNonEmpty(row.PaymentLink, row.Link)
	if ZapCashRowNeedsPaymentLink(channel, row.Stage) && paymentLink == "" {
		return sdkModels.CommApiRequestBody{}, fmt.Errorf("line %d: PaymentLink required for collection %s stage %.2f", row.LineNo, channel, row.Stage)
	}
	if channel == variables.PUSH && len(row.DeviceTokens) == 0 {
		return sdkModels.CommApiRequestBody{}, fmt.Errorf("line %d: DeviceTokens required for PUSH", row.LineNo)
	}
	process := strings.TrimSpace(row.ProcessName)
	if process == "" {
		process = "zapcash"
	}
	campaignDate := strings.TrimSpace(row.CampaignDate)
	if campaignDate == "" {
		campaignDate = opts.Now().In(istLocation).Format("2006-01-02")
	}
	slot := strings.TrimSpace(row.CollectionSlot)
	if slot == "" {
		slot = "slot-1"
	}
	payload := sdkModels.CommApiRequestBody{
		Client:             client,
		Channel:            channel,
		ProcessName:        process,
		Mobile:             row.Phone,
		Source:             Source,
		SourceRowId:        row.LineNo,
		EventId:            EventID(opts.JobName, opts.RunID, row.LineNo),
		IsPriority:         channel != variables.PUSH,
		Vendor:             strings.ToUpper(row.Vendor),
		TemplateReference:  firstNonEmpty(row.TemplateReference, row.TemplateName),
		Stage:              row.Stage,
		CustomerName:       row.CustomerName,
		LoanId:             row.ApplicationNumber,
		ApplicationNumber:  row.ApplicationNumber,
		EmiAmount:          row.EmiAmount,
		DueDate:            row.DueDate,
		PaymentLink:        paymentLink,
		TotalPayableAmount: row.TotalPayableAmount,
		TodayPayableAmount: row.TodayPayableAmount,
		SavingAmount:       row.SavingAmount,
		BounceCharge:       row.BounceCharge,
		CampaignDate:       campaignDate,
		CollectionSlot:     slot,
		BatchId:            row.BatchId,
		UploadedBy:         row.UploadedBy,
		CommId:             sdkServices.GenerateCommID(client),
	}
	if channel == variables.PUSH {
		payload.DeviceTokens = row.DeviceTokens
		payload.UserId = row.UserId
		payload.NotificationEvent = row.NotificationEvent
		payload.DeepLink = row.DeepLink
		payload.Description = row.Description
	}
	return payload, nil
}

// ZapCashRowNeedsPaymentLink mirrors the nurture rule: collection stages 11–13
// on WhatsApp/RCS are not sent without a payment link.
func ZapCashRowNeedsPaymentLink(channel string, stage float64) bool {
	channel = strings.ToUpper(strings.TrimSpace(channel))
	if channel != variables.WhatsApp && channel != variables.RCS {
		return false
	}
	whole := int(stage)
	return whole >= 11 && whole <= 13
}

func buildMarketingWAPayload(
	ctx context.Context,
	opts PublishOptions,
	row Row,
	catalogCache map[string][]internalredis.WhatsappTemplateCatalogEntry,
) (sdkModels.CommApiRequestBody, error) {
	client := opts.Client
	if client == "" {
		client = opts.Lane.Client
	}
	payload := sdkModels.CommApiRequestBody{
		Client:                 client,
		Channel:                variables.WhatsApp,
		ProcessName:            row.Process,
		Mobile:                 row.Phone,
		Source:                 Source,
		SourceRowId:            row.LineNo,
		EventId:                EventID(opts.JobName, opts.RunID, row.LineNo),
		IsPriority:             true,
		Vendor:                 strings.ToUpper(row.Vendor),
		TemplateReference:      row.TemplateName,
		TemplateVariableValues: row.VariablesValue,
		AppId:                  row.AppId,
		PaymentLink:            row.Link,
		Tag1:                   row.Tag1,
		Tag2:                   row.Tag2,
		DynamicMobile:          row.DynamicMobile,
		Base:                   row.Base,
		BatchId:                row.BatchId,
		UploadedBy:             row.UploadedBy,
		IsFollowUpMessage:      row.IsFollowUpMessage,
		ScheduledAt:            row.ScheduledAt,
		CommId:                 sdkServices.GenerateCommID(client),
	}

	templateName := strings.TrimSpace(row.TemplateName)
	appID := strings.TrimSpace(row.AppId)
	vendor := strings.TrimSpace(row.Vendor)
	// Fully specified rows (template + AppId + vendor) skip RR.
	// Template+AppId without vendor must still resolve vendor from the catalog —
	// otherwise the consumer may pick an incompatible vendor.
	if templateName != "" && appID != "" && vendor != "" {
		payload.TrustPayloadWhatsappIdentity = true
		return payload, nil
	}

	catalog, err := loadWhatsappCatalog(ctx, client, row.Process, catalogCache)
	if err != nil {
		return payload, err
	}

	if templateName != "" && appID != "" && vendor == "" {
		resolvedVendor, err := vendorForTemplateApp(catalog, templateName, appID, row.Link)
		if err != nil {
			return payload, err
		}
		payload.Vendor = strings.ToUpper(resolvedVendor)
		payload.TrustPayloadWhatsappIdentity = true
		return payload, nil
	}

	// In-memory RR over the cached catalog (no per-row Redis sticky). EventId is
	// already unique per job/runId/line and the payload trusts this identity.
	rr := opts.RRCounters
	if rr == nil {
		rr = &internalredis.LocalWhatsappTemplateCounters{}
		opts.RRCounters = rr
	}
	assigned, err := internalredis.ResolveWhatsappTemplateIdentityLocal(
		ctx,
		client,
		row.Process,
		row.TemplateName,
		row.AppId,
		row.Vendor,
		row.Link,
		catalog,
		rr,
	)
	if err != nil {
		return payload, err
	}
	payload.TemplateReference = assigned.TemplateName
	payload.Vendor = strings.ToUpper(assigned.Vendor)
	payload.AppId = assigned.AppId
	payload.TrustPayloadWhatsappIdentity = true
	return payload, nil
}

func loadWhatsappCatalog(
	_ context.Context,
	client, process string,
	catalogCache map[string][]internalredis.WhatsappTemplateCatalogEntry,
) ([]internalredis.WhatsappTemplateCatalogEntry, error) {
	cacheKey := strings.ToLower(strings.TrimSpace(client)) + "|" + strings.ToLower(strings.TrimSpace(process))
	if catalog, ok := catalogCache[cacheKey]; ok {
		return catalog, nil
	}
	// Use the process-wide TemplateDetails snapshot (boot + admin/update refresh).
	// Do not re-query SQL — send path already depends on the same cache.
	rows, err := cache.ListActiveWhatsappTemplates(client, process)
	if err != nil {
		return nil, wrapFatalCatalog(err)
	}
	if len(rows) == 0 {
		return nil, wrapFatalCatalog(fmt.Errorf("no active whatsapp templates for process %s", process))
	}
	catalog := make([]internalredis.WhatsappTemplateCatalogEntry, 0, len(rows))
	for _, r := range rows {
		catalog = append(catalog, internalredis.WhatsappTemplateCatalogEntry{
			TemplateName: r.TemplateName,
			Vendor:       r.Vendor,
			AppId:        r.AppId,
			Link:         r.Link,
		})
	}
	catalogCache[cacheKey] = catalog
	return catalog, nil
}

func vendorForTemplateApp(
	catalog []internalredis.WhatsappTemplateCatalogEntry,
	templateName, appID, link string,
) (string, error) {
	link = strings.TrimSpace(link)
	vendors := make(map[string]struct{})
	var chosen string
	for _, row := range catalog {
		if !strings.EqualFold(strings.TrimSpace(row.TemplateName), templateName) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(row.AppId), appID) {
			continue
		}
		if link != "" && strings.TrimSpace(row.Link) != link {
			continue
		}
		v := strings.TrimSpace(row.Vendor)
		if v == "" {
			continue
		}
		key := strings.ToUpper(v)
		if _, ok := vendors[key]; !ok {
			vendors[key] = struct{}{}
			chosen = v
		}
	}
	switch len(vendors) {
	case 0:
		if link != "" {
			return "", fmt.Errorf("no active whatsapp template %s appId %s link %s", templateName, appID, link)
		}
		return "", fmt.Errorf("no active whatsapp template %s appId %s", templateName, appID)
	case 1:
		return chosen, nil
	default:
		return "", fmt.Errorf("ambiguous vendor for template %s appId %s; set Vendor in CSV", templateName, appID)
	}
}

// SQSBatchSender is the SendMessageBatch surface used by publish (real *sqs.SQS or tests).
type SQSBatchSender interface {
	SendMessageBatch(*sqs.SendMessageBatchInput) (*sqs.SendMessageBatchOutput, error)
}

// ContiguousSentPrefix returns how many leading payload slots succeeded (index order).
func ContiguousSentPrefix(ok []bool) int {
	n := 0
	for _, v := range ok {
		if !v {
			break
		}
		n++
	}
	return n
}

// SendSQSBatchesConcurrent publishes payloads in chunks of 10 with bounded parallelism.
func SendSQSBatchesConcurrent(client SQSBatchSender, queueURL string, payloads []sdkModels.CommApiRequestBody, concurrency int) error {
	_, err := sendSQSBatches(client, queueURL, payloads, concurrency, nil)
	return err
}

// SendSQSBatchesConcurrentWithHeartbeat is like SendSQSBatchesConcurrent but refreshes
// the runlock during a long flush and returns the contiguous successful prefix length.
func SendSQSBatchesConcurrentWithHeartbeat(
	client SQSBatchSender,
	queueURL string,
	payloads []sdkModels.CommApiRequestBody,
	concurrency int,
	heartbeat func() error,
) (sent int, err error) {
	return sendSQSBatches(client, queueURL, payloads, concurrency, heartbeat)
}

func sendSQSBatches(
	client SQSBatchSender,
	queueURL string,
	payloads []sdkModels.CommApiRequestBody,
	concurrency int,
	heartbeat func() error,
) (sent int, err error) {
	if client == nil {
		return 0, fmt.Errorf("sqs client is nil")
	}
	if concurrency < 1 {
		concurrency = sqsSendConcurrency
	}
	type chunkJob struct {
		start int
		end   int
	}
	jobs := make([]chunkJob, 0, (len(payloads)+sqsBatchSize-1)/sqsBatchSize)
	for start := 0; start < len(payloads); start += sqsBatchSize {
		end := start + sqsBatchSize
		if end > len(payloads) {
			end = len(payloads)
		}
		jobs = append(jobs, chunkJob{start: start, end: end})
	}
	if len(jobs) == 0 {
		return 0, nil
	}
	if concurrency > len(jobs) {
		concurrency = len(jobs)
	}

	ok := make([]bool, len(payloads))
	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	heartbeatDone := make(chan struct{})
	if heartbeat != nil {
		go func() {
			ticker := time.NewTicker(lockHeartbeatEvery)
			defer ticker.Stop()
			for {
				select {
				case <-heartbeatDone:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					if hbErr := heartbeat(); hbErr != nil {
						select {
						case errCh <- hbErr:
							cancel()
						default:
						}
						return
					}
				}
			}
		}()
	}

	// Ordered job queue so concurrency=1 processes chunks in index order (stable
	// contiguous prefix on partial failure). Higher concurrency may finish out of
	// order; ContiguousSentPrefix stays conservative.
	jobCh := make(chan chunkJob, len(jobs))
	for _, job := range jobs {
		jobCh <- job
	}
	close(jobCh)

	worker := func() {
		defer wg.Done()
		for job := range jobCh {
			select {
			case <-ctx.Done():
				return
			default:
			}

			chunk := payloads[job.start:job.end]
			entries := make([]*sqs.SendMessageBatchRequestEntry, 0, len(chunk))
			for i, p := range chunk {
				body, marshalErr := json.Marshal(p)
				if marshalErr != nil {
					select {
					case errCh <- fmt.Errorf("marshal payload: %w", marshalErr):
						cancel()
					default:
					}
					return
				}
				id := fmt.Sprintf("%d", job.start+i)
				entries = append(entries, &sqs.SendMessageBatchRequestEntry{
					Id:          aws.String(id),
					MessageBody: aws.String(string(body)),
				})
			}
			out, sendErr := client.SendMessageBatch(&sqs.SendMessageBatchInput{
				QueueUrl: aws.String(queueURL),
				Entries:  entries,
			})
			if sendErr != nil {
				select {
				case errCh <- fmt.Errorf("sqs SendMessageBatch: %w", sendErr):
					cancel()
				default:
				}
				return
			}
			if out != nil && len(out.Failed) > 0 {
				select {
				case errCh <- fmt.Errorf("sqs SendMessageBatch partial failure: %s", aws.StringValue(out.Failed[0].Message)):
					cancel()
				default:
				}
				return
			}
			for i := job.start; i < job.end; i++ {
				ok[i] = true
			}
		}
	}
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go worker()
	}
	wg.Wait()
	close(heartbeatDone)

	sent = ContiguousSentPrefix(ok)
	select {
	case err := <-errCh:
		return sent, err
	default:
		return sent, nil
	}
}
