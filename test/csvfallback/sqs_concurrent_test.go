package csvfallback_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

type fakeSQS struct {
	delay     time.Duration
	inFlight  int32
	maxFlight int32
	calls     int32
	mu        sync.Mutex
	bodies    []string
}

func (f *fakeSQS) SendMessageBatch(in *sqs.SendMessageBatchInput) (*sqs.SendMessageBatchOutput, error) {
	cur := atomic.AddInt32(&f.inFlight, 1)
	defer atomic.AddInt32(&f.inFlight, -1)
	for {
		prev := atomic.LoadInt32(&f.maxFlight)
		if cur <= prev || atomic.CompareAndSwapInt32(&f.maxFlight, prev, cur) {
			break
		}
	}
	atomic.AddInt32(&f.calls, 1)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range in.Entries {
		if e != nil && e.MessageBody != nil {
			f.bodies = append(f.bodies, *e.MessageBody)
		}
	}
	return &sqs.SendMessageBatchOutput{}, nil
}

func TestSendSQSBatchesConcurrentOverlaps(t *testing.T) {
	fake := &fakeSQS{delay: 40 * time.Millisecond}
	payloads := make([]sdkModels.CommApiRequestBody, 50)
	for i := range payloads {
		payloads[i] = sdkModels.CommApiRequestBody{Mobile: fmt.Sprintf("%010d", i)}
	}

	start := time.Now()
	if err := csvfallback.SendSQSBatchesConcurrent(fake, "https://example.invalid/q", payloads, 8); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)

	// 50 payloads → 5 chunks of 10. Serial would be ~200ms; concurrent 8 should finish near one wave.
	if elapsed > 120*time.Millisecond {
		t.Fatalf("elapsed=%s want concurrent overlap (maxFlight=%d calls=%d)", elapsed, fake.maxFlight, fake.calls)
	}
	if atomic.LoadInt32(&fake.maxFlight) < 2 {
		t.Fatalf("maxFlight=%d want >=2 concurrent SendMessageBatch", fake.maxFlight)
	}
	if atomic.LoadInt32(&fake.calls) != 5 {
		t.Fatalf("calls=%d want 5", fake.calls)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.bodies) != 50 {
		t.Fatalf("bodies=%d want 50", len(fake.bodies))
	}
}

func TestSendSQSBatchesConcurrentPropagatesFailure(t *testing.T) {
	failing := &failSQS{failAt: 2}
	payloads := make([]sdkModels.CommApiRequestBody, 30)
	err := csvfallback.SendSQSBatchesConcurrent(failing, "https://example.invalid/q", payloads, 4)
	if err == nil {
		t.Fatal("expected error")
	}
}

type failSQS struct {
	n      int32
	failAt int32
}

func (f *failSQS) SendMessageBatch(*sqs.SendMessageBatchInput) (*sqs.SendMessageBatchOutput, error) {
	n := atomic.AddInt32(&f.n, 1)
	if n == f.failAt {
		return nil, fmt.Errorf("boom")
	}
	time.Sleep(10 * time.Millisecond)
	return &sqs.SendMessageBatchOutput{}, nil
}
