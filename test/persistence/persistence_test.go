package persistence_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	redislib "github.com/redis/go-redis/v9"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/models/redisModels"
	"github.com/wecredit/communication-sdk/internal/persistence"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

type fakeProducerRedis struct {
	mu       sync.Mutex
	length   int64
	xaddID   string
	xaddErr  error
	xadds    int
	xaddKeys []string
	xaddArgs []interface{}
}

type fakeRedisSafetyClient struct {
	info        string
	infoErr     error
	policy      map[string]string
	configErr   error
	configCalls int
}

type fakeBusinessLockRedis struct {
	mu     sync.Mutex
	owners map[string]string
}

func (f *fakeBusinessLockRedis) SetNX(_ context.Context, key string, value interface{}, _ time.Duration) *redislib.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.owners == nil {
		f.owners = make(map[string]string)
	}
	if _, exists := f.owners[key]; exists {
		return redislib.NewBoolResult(false, nil)
	}
	f.owners[key] = fmt.Sprint(value)
	return redislib.NewBoolResult(true, nil)
}

func (f *fakeBusinessLockRedis) Eval(_ context.Context, script string, keys []string, args ...interface{}) *redislib.Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := keys[0]
	token := fmt.Sprint(args[0])
	if f.owners[key] != token {
		return redislib.NewCmdResult(int64(0), nil)
	}
	if strings.Contains(script, "DEL") {
		delete(f.owners, key)
	}
	return redislib.NewCmdResult(int64(1), nil)
}

func (f *fakeRedisSafetyClient) Info(context.Context, ...string) *redislib.StringCmd {
	return redislib.NewStringResult(f.info, f.infoErr)
}

func (f *fakeRedisSafetyClient) ConfigGet(context.Context, string) *redislib.MapStringStringCmd {
	f.configCalls++
	return redislib.NewMapStringStringResult(f.policy, f.configErr)
}

func (f *fakeProducerRedis) XLen(context.Context, string) *redislib.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	return redislib.NewIntResult(f.length, nil)
}

func (f *fakeProducerRedis) Eval(_ context.Context, _ string, keys []string, args ...interface{}) *redislib.Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.xaddKeys, f.xaddArgs = keys, args
	limit, _ := args[0].(int64)
	if f.length >= limit {
		return redislib.NewCmdResult(nil, redislib.Nil)
	}
	f.xadds++
	if f.xaddErr == nil {
		f.length++
	}
	return redislib.NewCmdResult(f.xaddID, f.xaddErr)
}

func TestAsyncEnabledRequiresFlagAndBudget(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })
	config.Configs.CommAsyncWriteChannels = "wecredit:sms"
	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:sms:100"
	if !persistence.AsyncEnabled("WECREDIT", "SMS") {
		t.Fatal("expected supported channel to be enabled")
	}
	config.Configs.CommWriteStreamBudgetOverrides = ""
	if persistence.AsyncEnabled("wecredit", "sms") {
		t.Fatal("async write must stay off without a verified stream budget")
	}
}

func TestVerifyRedisSafetyAcceptsElastiCacheServerlessWithoutConfigGet(t *testing.T) {
	client := &fakeRedisSafetyClient{
		info:      "# Server\r\nvalkey_version:8.1.0\r\n",
		configErr: errors.New("ERR unknown command 'config'"),
	}
	err := persistence.VerifyRedisSafety(
		context.Background(),
		client,
		"nurture-engine-example.serverless.aps1.cache.amazonaws.com:6379",
	)
	if err != nil {
		t.Fatalf("ElastiCache Serverless safety check failed: %v", err)
	}
	if client.configCalls != 0 {
		t.Fatalf("CONFIG GET calls = %d, want 0 for ElastiCache Serverless", client.configCalls)
	}
}

func TestVerifyRedisSafetyKeepsStrictPolicyCheckForOtherRedis(t *testing.T) {
	for _, test := range []struct {
		name    string
		policy  string
		wantErr bool
	}{
		{name: "noeviction", policy: "noeviction"},
		{name: "volatile lru", policy: "volatile-lru", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeRedisSafetyClient{
				info:   "# Server\r\nredis_version:7.2.0\r\n",
				policy: map[string]string{"maxmemory-policy": test.policy},
			}
			err := persistence.VerifyRedisSafety(context.Background(), client, "localhost:6379")
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr=%t", err, test.wantErr)
			}
			if client.configCalls != 1 {
				t.Fatalf("CONFIG GET calls = %d, want 1", client.configCalls)
			}
		})
	}
}

func TestVerifyRedisSafetyRejectsOldServerlessEngine(t *testing.T) {
	client := &fakeRedisSafetyClient{info: "# Server\r\nredis_version:6.0.0\r\n"}
	err := persistence.VerifyRedisSafety(
		context.Background(),
		client,
		"cache.serverless.aps1.cache.amazonaws.com:6379",
	)
	if err == nil || !strings.Contains(err.Error(), "require >=6.2") {
		t.Fatalf("error = %v, want version rejection", err)
	}
	if client.configCalls != 0 {
		t.Fatalf("CONFIG GET calls = %d, want 0 after version rejection", client.configCalls)
	}
}

func TestMarketingSMSRecordRequiresSealedHitAt(t *testing.T) {
	_, err := persistence.MarketingSMSRecord(sdkModels.CommApiRequestBody{SourceRowId: 42}, nil, redisModels.MobileChannelRedisData{TransactionId: "provider-1"})
	if !errors.Is(err, persistence.ErrMissingHitAt) {
		t.Fatalf("error = %v, want ErrMissingHitAt", err)
	}
}

func TestMarketingSMSRecordUsesTerminalProviderIdentity(t *testing.T) {
	hitAt := time.Date(2026, 10, 28, 10, 30, 0, 0, time.UTC)
	record, err := persistence.MarketingSMSRecord(sdkModels.CommApiRequestBody{
		Source: "marketing", SourceRowId: 42, Client: "wecredit", Channel: "SMS",
		EventId: "event-42", Vendor: "SINCH", ProcessName: "CREDITT",
	}, nil, redisModels.MobileChannelRedisData{
		TransactionId: "txn-42", ProviderMessageID: "provider-42",
		Outcome: "submitted", HitAt: hitAt.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	if record.TransactionID != "provider-42" || record.Outcome != "SENT" || !record.HitAt.Equal(hitAt) {
		t.Fatalf("record = %+v", record)
	}
}

func TestMarketingSMSRecordNormalizesTerminalOutcomes(t *testing.T) {
	hitAt := time.Date(2026, 10, 29, 10, 30, 0, 0, time.UTC).Format(time.RFC3339Nano)
	for input, want := range map[string]string{
		"FAILED_FINAL": "FAILED", "SKIPPED": "FAILED", "ALREADY_DONE": "SENT",
		"<nil>": "FAILED", "<NIL>": "FAILED", "UNKNOWN": "FAILED",
	} {
		t.Run(input, func(t *testing.T) {
			record, err := persistence.MarketingSMSRecord(sdkModels.CommApiRequestBody{
				Source: "marketing", SourceRowId: 42, Client: "wecredit", Channel: "SMS",
			}, nil, redisModels.MobileChannelRedisData{Outcome: input, HitAt: hitAt})
			if err != nil {
				t.Fatal(err)
			}
			if record.Outcome != want {
				t.Fatalf("outcome = %q, want %q", record.Outcome, want)
			}
		})
	}
}

func TestMarketingSMSRecordNilOutcomeWithTxnIsSent(t *testing.T) {
	hitAt := time.Date(2026, 10, 29, 10, 30, 0, 0, time.UTC).Format(time.RFC3339Nano)
	record, err := persistence.MarketingSMSRecord(sdkModels.CommApiRequestBody{
		Source: "marketing", SourceRowId: 42, Client: "wecredit", Channel: "SMS",
	}, map[string]interface{}{"Outcome": nil}, redisModels.MobileChannelRedisData{
		Outcome: "<nil>", TransactionId: "txn-1", HitAt: hitAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if record.Outcome != "SENT" || record.TransactionID != "txn-1" {
		t.Fatalf("record = %+v", record)
	}
}

func TestMarketingWhatsappRecordPreservesRawBoundaryWhitespace(t *testing.T) {
	hitAt := time.Date(2026, 10, 29, 10, 30, 0, 0, time.UTC)
	record, err := persistence.MarketingWhatsappRecord(sdkModels.CommApiRequestBody{
		SourceRowId: 42, Client: "wecredit", Channel: "WHATSAPP",
	}, map[string]interface{}{
		"RawPayload": "  payload\n", "RawResponse": "\tresponse  ",
	}, redisModels.MobileChannelRedisData{Outcome: "submitted", HitAt: hitAt.Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	if record.RawPayload != "  payload\n" || record.RawResponse != "\tresponse  " {
		t.Fatalf("raw values changed: payload=%q response=%q", record.RawPayload, record.RawResponse)
	}
}

func TestProducerPausesAtEightyPercentAndResumesAtSixty(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })
	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:sms:100"
	fake := &fakeProducerRedis{length: 80, xaddID: "1-0"}
	producer := persistence.NewProducer(fake)
	record := persistence.Record{Client: "wecredit", Channel: "sms", Mapper: persistence.MapperMarketingSMS, HitAt: time.Now()}
	if _, err := producer.Enqueue(context.Background(), record); !errors.Is(err, persistence.ErrStreamHighWater) {
		t.Fatalf("error = %v, want high-water pause", err)
	}
	if fake.xadds != 0 {
		t.Fatal("paused producer must not XADD")
	}
	fake.length = 61
	if _, err := producer.Enqueue(context.Background(), record); !errors.Is(err, persistence.ErrStreamHighWater) {
		t.Fatalf("61%% must remain paused, error=%v", err)
	}
	fake.length = 60
	if _, err := producer.Enqueue(context.Background(), record); err != nil {
		t.Fatalf("60%% must resume: %v", err)
	}
	if fake.xadds != 1 {
		t.Fatalf("XADD count = %d, want 1", fake.xadds)
	}
}

func TestProducerReturnsXAddFailure(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })
	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:whatsapp:100"
	fake := &fakeProducerRedis{length: 0, xaddErr: errors.New("redis full")}
	producer := persistence.NewProducer(fake)
	_, err := producer.Enqueue(context.Background(), persistence.Record{
		Client: "wecredit", Channel: "whatsapp", Mapper: persistence.MapperMarketingWhatsapp, HitAt: time.Now(),
	})
	if err == nil {
		t.Fatal("expected XADD failure")
	}
}

func TestUnsealedCsvAuditAppendsWithSameSlotReceipt(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })
	config.Configs.CommWriteStreamBudgetOverrides = "csvfallback:zapcash-rcs:100"
	fake := &fakeProducerRedis{xaddID: "1-0"}
	t.Cleanup(persistence.SetProducerForTest(persistence.NewProducer(fake)))
	record := persistence.Record{Client: "csvfallback", Channel: "zapcash-rcs", EventID: "csvfallback/job/run/2"}
	id, err := persistence.EnqueueCsvFallbackWithoutSeal(context.Background(), record)
	if err != nil || id != "1-0" {
		t.Fatalf("enqueue id=%q err=%v", id, err)
	}
	if len(fake.xaddKeys) != 2 || fake.xaddKeys[0] != "commwrite:{csvfallback:zapcash-rcs}:write" ||
		fake.xaddKeys[1] != "commwrite:{csvfallback:zapcash-rcs}:audit-queued:csvfallback/job/run/2" || fake.xaddArgs[1] != int64(86400) {
		t.Fatalf("append keys=%v args=%v", fake.xaddKeys, fake.xaddArgs)
	}
}

func TestProducerAtomicallyCapsConcurrentEnqueue(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })
	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:sms:10"
	fake := &fakeProducerRedis{xaddID: "1-0"}
	producer := persistence.NewProducer(fake)
	record := persistence.Record{Client: "wecredit", Channel: "sms", HitAt: time.Now()}

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := producer.Enqueue(context.Background(), record)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	accepted := 0
	for err := range errs {
		if err == nil {
			accepted++
		} else if !errors.Is(err, persistence.ErrStreamHighWater) {
			t.Fatal(fmt.Errorf("unexpected enqueue error: %w", err))
		}
	}
	if accepted != 8 || fake.length != 8 {
		t.Fatalf("accepted=%d length=%d, want atomic 80%% cap of 8", accepted, fake.length)
	}
}

func TestStreamAndPoisonKeysShareRedisClusterSlot(t *testing.T) {
	stream := persistence.StreamKey("WeCredit", "SMS")
	poison := persistence.PoisonStreamKey("wecredit:sms")
	if stream != "commwrite:{wecredit:sms}:write" {
		t.Fatalf("stream key = %q", stream)
	}
	if poison != "commwrite:{wecredit:sms}:poison" {
		t.Fatalf("poison key = %q", poison)
	}
}

func TestWaitForCapacityPausesUntilResumeThreshold(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })
	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:sms:100"
	fake := &fakeProducerRedis{length: 80, xaddID: "1-0"}
	producer := persistence.NewProducer(fake)
	restore := persistence.SetAdmissionVerifyIntervalForTest(10 * time.Millisecond)
	t.Cleanup(restore)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- producer.WaitForCapacity(ctx, "wecredit", "sms") }()
	select {
	case err := <-done:
		t.Fatalf("paused admission returned early: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	fake.mu.Lock()
	fake.length = 60
	fake.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("resume failed: %v", err)
	}
}

func TestWaitForCapacityHonorsCancellation(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })
	config.Configs.CommWriteStreamBudgetOverrides = "wecredit:sms:100"
	producer := persistence.NewProducer(&fakeProducerRedis{length: 80})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := producer.WaitForCapacity(ctx, "wecredit", "sms"); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context cancellation", err)
	}
}

func TestBatchLimitsStayBelowSQLServerParameterLimit(t *testing.T) {
	if got := persistence.BatchLimit(persistence.MapperMarketingSMS); got != 140 {
		t.Fatalf("SMS batch = %d, want 140", got)
	}
	if got := persistence.BatchParameterCount(persistence.MapperMarketingSMS); got != 1820 || got > 2100 {
		t.Fatalf("SMS parameters = %d, want 1820 and <=2100", got)
	}
	if got := persistence.BatchLimit(persistence.MapperMarketingWhatsapp); got != 70 {
		t.Fatalf("WhatsApp batch = %d, want 70", got)
	}
	if got := persistence.BatchParameterCount(persistence.MapperMarketingWhatsapp); got != 1470 || got > 2100 {
		t.Fatalf("WhatsApp parameters = %d, want 1470 and <=2100", got)
	}
	if got := persistence.BatchParameterCount(persistence.MapperZapCashPushCore); got > 2100 {
		t.Fatalf("ZapCash Core parameter budget = %d, want <=2100", got)
	}
}

func TestCoreAuditBatchChunksExpandedPushRows(t *testing.T) {
	// Nine-column PUSH output rows: 2100/9 = 233 rows per INSERT chunk.
	const columns = 9
	limit := persistence.CoreAuditBatchRowLimitForTest(columns)
	if limit != 2100/columns {
		t.Fatalf("row limit = %d, want %d", limit, 2100/columns)
	}
	expanded := 50 * 5 // 50 stream records × 5 tokens
	if expanded <= limit {
		t.Fatalf("fixture too small to require chunking: expanded=%d limit=%d", expanded, limit)
	}
	chunks := (expanded + limit - 1) / limit
	if chunks < 2 {
		t.Fatalf("expected multiple chunks for %d rows at limit %d", expanded, limit)
	}
	if limit*columns > 2100 {
		t.Fatalf("chunk would exceed parameter limit: %d", limit*columns)
	}
}

func TestBusinessLockKeysUseLaneAndNonPIIIdentity(t *testing.T) {
	whatsapp := persistence.BusinessLockKeyForTest("wecredit:whatsapp", persistence.Record{
		Mapper: persistence.MapperMarketingWhatsapp, SourceRowID: 42,
	})
	if whatsapp != "commwrite:lock:{wecredit:whatsapp}:42" {
		t.Fatalf("WhatsApp lock key = %q", whatsapp)
	}
	sms := persistence.BusinessLockKeyForTest("wecredit:sms", persistence.Record{
		Mapper: persistence.MapperMarketingSMS, Source: "secret-source", SourceRowID: 42, Channel: "SMS",
	})
	if !strings.HasPrefix(sms, "commwrite:lock:{wecredit:sms}:") || strings.Contains(sms, "secret-source") || strings.Contains(sms, ":42") {
		t.Fatalf("SMS lock key exposed identity: %q", sms)
	}
}

func TestBusinessLockOwnershipProtectsRenewAndRelease(t *testing.T) {
	client := &fakeBusinessLockRedis{}
	ctx := context.Background()
	if ok, err := persistence.AcquireBusinessLockForTest(ctx, client, "key", "owner-a"); err != nil || !ok {
		t.Fatalf("acquire owner-a ok=%t err=%v", ok, err)
	}
	if ok, err := persistence.AcquireBusinessLockForTest(ctx, client, "key", "owner-b"); err != nil || ok {
		t.Fatalf("duplicate acquire ok=%t err=%v", ok, err)
	}
	if ok, err := persistence.RenewBusinessLockForTest(ctx, client, "key", "owner-b"); err != nil || ok {
		t.Fatalf("wrong-token renew ok=%t err=%v", ok, err)
	}
	if ok, err := persistence.ReleaseBusinessLockForTest(ctx, client, "key", "owner-b"); err != nil || ok {
		t.Fatalf("wrong-token release ok=%t err=%v", ok, err)
	}
	if ok, err := persistence.RenewBusinessLockForTest(ctx, client, "key", "owner-a"); err != nil || !ok {
		t.Fatalf("owner renew ok=%t err=%v", ok, err)
	}
	if ok, err := persistence.ReleaseBusinessLockForTest(ctx, client, "key", "owner-a"); err != nil || !ok {
		t.Fatalf("owner release ok=%t err=%v", ok, err)
	}
	if ok, err := persistence.AcquireBusinessLockForTest(ctx, client, "key", "owner-b"); err != nil || !ok {
		t.Fatalf("reacquire after release ok=%t err=%v", ok, err)
	}
}

func TestBusinessLocksAllowDifferentIdentitiesConcurrently(t *testing.T) {
	client := &fakeBusinessLockRedis{}
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	for _, key := range []string{"key-a", "key-b"} {
		wg.Add(1)
		go func(lockKey string) {
			defer wg.Done()
			ok, _ := persistence.AcquireBusinessLockForTest(ctx, client, lockKey, lockKey+"-owner")
			results <- ok
		}(key)
	}
	wg.Wait()
	close(results)
	for ok := range results {
		if !ok {
			t.Fatal("distinct identities should acquire concurrently")
		}
	}
}

func TestAutoClaimContinuesAcrossEmptyCursorPage(t *testing.T) {
	if !persistence.ContinueAutoClaimForTest("0-0", "123-0", false) {
		t.Fatal("XAUTOCLAIM must continue when Redis advances an empty page cursor")
	}
	if persistence.ContinueAutoClaimForTest("123-0", "0-0", false) {
		t.Fatal("XAUTOCLAIM must stop only at the terminal cursor")
	}
	if persistence.ContinueAutoClaimForTest("123-0", "123-0", false) {
		t.Fatal("XAUTOCLAIM must stop a non-advancing cursor")
	}
}

func TestTransientSQLWriteRetriesImmediatelyWithBoundedAttempts(t *testing.T) {
	var calls int
	restore := persistence.SetWriteRecordsAttemptForTest(func(context.Context, []persistence.Record) error {
		calls++
		if calls < 3 {
			return errors.New("deadlock victim")
		}
		return nil
	}, time.Millisecond)
	t.Cleanup(restore)

	err := persistence.WriteRecordsWithRetryForTest(context.Background(), "wecredit:sms", []persistence.Record{{Mapper: persistence.MapperMarketingSMS}})
	if err != nil {
		t.Fatalf("retry did not recover: %v", err)
	}
	if calls != 3 {
		t.Fatalf("write attempts = %d, want 3", calls)
	}
}

func TestMarketingSMSRecordUsesTrackingFieldLimitsAndRedaction(t *testing.T) {
	hitAt := time.Date(2026, 10, 29, 10, 30, 0, 0, time.UTC)
	record, err := persistence.MarketingSMSRecord(sdkModels.CommApiRequestBody{
		Source: "marketing", SourceRowId: 42, Client: "wecredit", Channel: "SMS",
		Vendor: strings.Repeat("V", 40), EventId: "event-42",
	}, nil, redisModels.MobileChannelRedisData{
		Outcome: "rejected", ErrorMessage: "failed for 919876543210", HitAt: hitAt.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Vendor) != 30 {
		t.Fatalf("vendor length = %d, want 30", len(record.Vendor))
	}
	if strings.Contains(record.ErrorMessage, "919876543210") || !strings.Contains(record.ErrorMessage, "[REDACTED]") {
		t.Fatalf("error message was not redacted: %q", record.ErrorMessage)
	}
}

func TestZapCashCoreRecordRequiresHitAtAndCommId(t *testing.T) {
	_, err := persistence.ZapCashCoreRecord(sdkModels.CommApiRequestBody{
		Client: "zapcash", Channel: "RCS", CommId: "WC-1",
	}, map[string]interface{}{"CommId": "WC-1"}, map[string]interface{}{"IsSent": true}, redisModels.MobileChannelRedisData{
		TransactionId: "txn-1",
	})
	if !errors.Is(err, persistence.ErrMissingHitAt) {
		t.Fatalf("error = %v, want ErrMissingHitAt", err)
	}

	hitAt := time.Date(2026, 11, 13, 9, 30, 0, 0, time.UTC)
	_, err = persistence.ZapCashCoreRecord(sdkModels.CommApiRequestBody{
		Client: "zapcash", Channel: "RCS",
	}, map[string]interface{}{"Mobile": int64(1)}, map[string]interface{}{"IsSent": true}, redisModels.MobileChannelRedisData{
		TransactionId: "txn-1", Outcome: "submitted", HitAt: hitAt.Format(time.RFC3339Nano),
	})
	if err == nil || !strings.Contains(err.Error(), "CommId") {
		t.Fatalf("error = %v, want CommId required", err)
	}
}

func TestZapCashCoreRecordEncodesInputAndOutputJSON(t *testing.T) {
	hitAt := time.Date(2026, 11, 13, 9, 30, 0, 0, time.UTC)
	record, err := persistence.ZapCashCoreRecord(sdkModels.CommApiRequestBody{
		Client: "zapcash", Channel: "RCS", CommId: "WC-rcs-1", EventId: "event-1",
		Vendor: "PINNACLE", ProcessName: "ZAPCASH", Mobile: "9999999999",
	}, map[string]interface{}{"CommId": "WC-rcs-1", "Mobile": int64(9999999999), "Stage": 12.0},
		map[string]interface{}{"CommId": "WC-rcs-1", "IsSent": true, "TransactionId": "txn-9"},
		redisModels.MobileChannelRedisData{
			TransactionId: "txn-9", ProviderMessageID: "txn-9", Outcome: "submitted",
			HitAt: hitAt.Format(time.RFC3339Nano),
		})
	if err != nil {
		t.Fatal(err)
	}
	if record.Mapper != persistence.MapperZapCashRcsCore || record.Client != "zapcash" || record.Channel != "RCS" {
		t.Fatalf("record identity = %+v", record)
	}
	if !strings.Contains(record.InputJSON, "WC-rcs-1") || !strings.Contains(record.OutputJSON, "txn-9") {
		t.Fatalf("json payload missing: input=%q output=%q", record.InputJSON, record.OutputJSON)
	}
	if persistence.BatchLimit(record.Mapper) != 80 {
		t.Fatalf("batch limit = %d, want 80", persistence.BatchLimit(record.Mapper))
	}
	lock := persistence.BusinessLockKeyForTest("zapcash:rcs", record)
	if !strings.Contains(lock, "WC-rcs-1") {
		t.Fatalf("business lock = %q, want CommId", lock)
	}
}

func TestZapCashAsyncEnabledRequiresFlagAndBudget(t *testing.T) {
	old := config.Configs
	t.Cleanup(func() { config.Configs = old })
	config.Configs.CommAsyncWriteChannels = "zapcash:rcs"
	config.Configs.CommWriteStreamBudgetOverrides = "zapcash:rcs:1000"
	if !persistence.AsyncEnabled("ZAPCASH", "RCS") {
		t.Fatal("expected zapcash:rcs to be enabled")
	}
	config.Configs.CommWriteStreamBudgetOverrides = ""
	if persistence.AsyncEnabled("zapcash", "rcs") {
		t.Fatal("async write must stay off without a verified stream budget")
	}
}

func TestStampZapCashCoreCreatedOnUsesHitAt(t *testing.T) {
	hitAt := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	row := map[string]interface{}{
		"CommId":    "WC-1",
		"CreatedOn": time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC),
	}
	persistence.StampZapCashCoreCreatedOnForTest(row, hitAt)
	got, ok := row["CreatedOn"].(time.Time)
	if !ok || !got.Equal(hitAt) {
		t.Fatalf("CreatedOn = %v (%T), want HitAt %v", row["CreatedOn"], row["CreatedOn"], hitAt)
	}

	persistence.StampZapCashCoreCreatedOnForTest(row, time.Time{})
	if !row["CreatedOn"].(time.Time).Equal(hitAt) {
		t.Fatal("zero HitAt must not overwrite CreatedOn")
	}
}

func TestShouldEmitCommWriteStreamMetricsSkipsIdleLane(t *testing.T) {
	cases := []struct {
		name                    string
		length, pending, poison int64
		want                    bool
	}{
		{name: "fully drained", want: false},
		{name: "stream backlog", length: 1, want: true},
		{name: "pending only", pending: 3, want: true},
		{name: "poison only", poison: 2, want: true},
		{name: "mixed backlog", length: 10, pending: 1, poison: 1, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := persistence.ShouldEmitCommWriteStreamMetricsForTest(tc.length, tc.pending, tc.poison)
			if got != tc.want {
				t.Fatalf("ShouldEmitCommWriteStreamMetricsForTest(%d,%d,%d)=%v want %v",
					tc.length, tc.pending, tc.poison, got, tc.want)
			}
		})
	}
}

func TestZapCashPushCoreRecordEncodesOutputArray(t *testing.T) {
	hitAt := time.Date(2026, 11, 27, 9, 30, 0, 0, time.UTC)
	record, err := persistence.ZapCashPushCoreRecord(sdkModels.CommApiRequestBody{
		Client: "zapcash", Channel: "PUSH", CommId: "WC-push-1", EventId: "event-push-1",
		Vendor: "FCM", ProcessName: "ZAPCASH", Mobile: "9999999999",
	}, map[string]interface{}{"CommId": "WC-push-1", "Mobile": int64(9999999999)},
		[]map[string]interface{}{
			{"CommId": "WC-push-1", "IsSent": true, "ProviderMessageId": "msg-a"},
			{"CommId": "WC-push-1", "IsSent": false, "ErrorCode": "skipped"},
		},
		redisModels.MobileChannelRedisData{
			TransactionId: "msg-a", ProviderMessageID: "msg-a", Outcome: "submitted",
			HitAt: hitAt.Format(time.RFC3339Nano),
		})
	if err != nil {
		t.Fatal(err)
	}
	if record.Mapper != persistence.MapperZapCashPushCore || record.Channel != "PUSH" {
		t.Fatalf("record identity = %+v", record)
	}
	if !strings.HasPrefix(strings.TrimSpace(record.OutputJSON), "[") {
		t.Fatalf("PUSH OutputJSON must be an array, got %q", record.OutputJSON)
	}
	if !strings.Contains(record.OutputJSON, "msg-a") || !strings.Contains(record.OutputJSON, "skipped") {
		t.Fatalf("output array missing token rows: %q", record.OutputJSON)
	}
	if !persistence.IsZapCashCoreMapper(record.Mapper) {
		t.Fatal("PUSH mapper must be a ZapCash Core mapper")
	}
}
