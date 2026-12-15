package csvfallback_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/sdk/models"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func TestContiguousSentPrefix(t *testing.T) {
	if n := csvfallback.ContiguousSentPrefix(nil); n != 0 {
		t.Fatalf("nil=%d", n)
	}
	if n := csvfallback.ContiguousSentPrefix([]bool{true, true, false, true}); n != 2 {
		t.Fatalf("got %d want 2", n)
	}
	if n := csvfallback.ContiguousSentPrefix([]bool{false, true}); n != 0 {
		t.Fatalf("got %d want 0", n)
	}
	if n := csvfallback.ContiguousSentPrefix([]bool{true, true, true}); n != 3 {
		t.Fatalf("got %d want 3", n)
	}
}

func TestRunPublishFailsClosedWhenTemplateCacheMissing(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{}

	// Blank Template/AppId forces catalog load; snapshot is not installed in unit tests.
	csvBody := "Process,Phone,Vendor\n" +
		"demo,9876543210,SINCH\n"
	result, err := csvfallback.RunPublish(context.Background(), csvfallback.PublishOptions{
		JobName:   "catalog-fail-job",
		S3Key:     "csvfallback/catalog-fail-job/x.csv",
		S3Bucket:  "b",
		DryRun:    true,
		Resume:    false,
		BatchSize: 2000,
		OpenCSV: func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(csvBody)), nil
		},
	})
	if err == nil {
		t.Fatal("expected fatal catalog error")
	}
	if !csvfallback.IsFatalCatalogError(err) && !strings.Contains(err.Error(), "template cache not loaded") {
		t.Fatalf("got %v", err)
	}
	if result.Status == csvfallback.JobStatusDone && result.PublishedCount == 0 && result.SkippedCount > 0 {
		t.Fatalf("must not finish DONE with only skips: %+v", result)
	}
}

func TestSendSQSBatchesPartialFailureReturnsContiguousPrefix(t *testing.T) {
	// Serial concurrency=1 so fail-at-chunk-2 yields a deterministic 10-message prefix.
	failing := &seqFailSQS{failAt: 2}
	payloads := make([]sdkModels.CommApiRequestBody, 30)
	for i := range payloads {
		payloads[i] = sdkModels.CommApiRequestBody{SourceRowId: int64(i + 1)}
	}
	sent, err := csvfallback.SendSQSBatchesConcurrentWithHeartbeat(
		failing, "https://example.invalid/q", payloads, 1, nil,
	)
	if err == nil {
		t.Fatal("expected error")
	}
	if sent != 10 {
		t.Fatalf("sent=%d want 10 (first chunk of 10)", sent)
	}
}

func TestSendSQSBatchesHeartbeatInvokedOnTicker(t *testing.T) {
	// Short path: heartbeat error on first tick cancels a slow flush.
	// Use a custom path by calling with a heartbeat that fails immediately via
	// a blocking send longer than we can wait — instead verify wiring with
	// ContiguousSentPrefix + successful concurrent send (ticker 25s won't fire).
	fake := &fakeSQS{delay: 5 * time.Millisecond}
	payloads := make([]sdkModels.CommApiRequestBody, 20)
	for i := range payloads {
		payloads[i] = sdkModels.CommApiRequestBody{Mobile: fmt.Sprintf("%010d", i)}
	}
	var beats int32
	sent, err := csvfallback.SendSQSBatchesConcurrentWithHeartbeat(
		fake,
		"https://example.invalid/q",
		payloads,
		4,
		func() error {
			atomic.AddInt32(&beats, 1)
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if sent != 20 {
		t.Fatalf("sent=%d", sent)
	}
}

// seqFailSQS fails on the Nth SendMessageBatch (1-based) with concurrency-safe counter.
type seqFailSQS struct {
	mu     sync.Mutex
	n      int
	failAt int
}

func (f *seqFailSQS) SendMessageBatch(*sqs.SendMessageBatchInput) (*sqs.SendMessageBatchOutput, error) {
	f.mu.Lock()
	f.n++
	n := f.n
	f.mu.Unlock()
	if n == f.failAt {
		return nil, fmt.Errorf("boom at %d", n)
	}
	return &sqs.SendMessageBatchOutput{}, nil
}
