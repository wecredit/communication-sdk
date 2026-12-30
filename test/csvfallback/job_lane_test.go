package csvfallback_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/sdk/queue"

	goredis "github.com/redis/go-redis/v9"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	internalredis "github.com/wecredit/communication-sdk/internal/redis"
)

func TestStoredJobLaneTreatsLegacyJobsAsWeCreditWhatsapp(t *testing.T) {
	if got := csvfallback.StoredJobLane(csvfallback.JobState{}); got != "" {
		t.Fatalf("missing job lane = %q, want blank", got)
	}
	if got := csvfallback.StoredJobLane(csvfallback.JobState{Status: "paused"}); got != csvfallback.LaneWeCreditWhatsapp {
		t.Fatalf("legacy job lane = %q, want wecredit-whatsapp", got)
	}
	if got := csvfallback.StoredJobLane(csvfallback.JobState{Lane: " ZapCash-RCS ", Status: "running"}); got != csvfallback.LaneZapCashRCS {
		t.Fatalf("stored lane = %q, want zapcash-rcs", got)
	}
}

func TestEnsureJobLaneRejectsOtherLane(t *testing.T) {
	legacy := csvfallback.JobState{Status: "paused"}
	if err := csvfallback.EnsureJobLane(legacy, csvfallback.LaneWeCreditWhatsapp); err != nil {
		t.Fatalf("legacy job on wecredit-whatsapp: %v", err)
	}
	if err := csvfallback.EnsureJobLane(legacy, csvfallback.LaneZapCashIVR); !errors.Is(err, csvfallback.ErrJobLaneMismatch) {
		t.Fatalf("legacy job on zapcash-ivr err = %v, want lane mismatch", err)
	}
	if err := csvfallback.EnsureJobLane(csvfallback.JobState{}, csvfallback.LaneZapCashIVR); err != nil {
		t.Fatalf("unknown job must not be a lane mismatch: %v", err)
	}
}

func TestGetPauseStartRejectJobFromOtherLane(t *testing.T) {
	client, stub := newJobLaneRedis(t)
	stub.hset("csvfallback:{sms-job}:job", "lane", csvfallback.LaneWeCreditSMS)
	stub.hset("csvfallback:{sms-job}:job", "status", "paused")
	ctx := context.Background()

	if _, err := csvfallback.GetJob(ctx, client, "sms-job", csvfallback.LaneZapCashIVR); !errors.Is(err, csvfallback.ErrJobLaneMismatch) {
		t.Fatalf("GetJob err = %v, want lane mismatch", err)
	}
	if _, err := csvfallback.PauseJob(ctx, client, "sms-job", csvfallback.LaneZapCashIVR); !errors.Is(err, csvfallback.ErrJobLaneMismatch) {
		t.Fatalf("PauseJob err = %v, want lane mismatch", err)
	}
	if stub.hget("csvfallback:{sms-job}:job", "pauseRequested") != "" {
		t.Fatal("PauseJob on another lane must not request a pause")
	}

	prev := internalredis.RDB
	internalredis.RDB = client
	t.Cleanup(func() { internalredis.RDB = prev })
	_, err := csvfallback.StartJob(ctx, csvfallback.StartRequest{JobName: "sms-job", Lane: csvfallback.LaneZapCashIVR})
	if !errors.Is(err, csvfallback.ErrJobLaneMismatch) {
		t.Fatalf("StartJob err = %v, want lane mismatch", err)
	}

	state, err := csvfallback.GetJob(ctx, client, "sms-job", csvfallback.LaneWeCreditSMS)
	if err != nil || state.Lane != csvfallback.LaneWeCreditSMS {
		t.Fatalf("GetJob on own lane = %+v err=%v", state, err)
	}
}

func TestParallelJobsTakeIndependentRunLocks(t *testing.T) {
	client, _ := newJobLaneRedis(t)
	ctx := context.Background()

	jobs := []string{"job-a", "job-b", "job-c"}
	var wg sync.WaitGroup
	results := make([]bool, len(jobs))
	errs := make([]error, len(jobs))
	for i, job := range jobs {
		wg.Add(1)
		go func(i int, job string) {
			defer wg.Done()
			_, results[i], errs[i] = csvfallback.TryAcquireRunLock(ctx, client, job)
		}(i, job)
	}
	wg.Wait()
	for i, job := range jobs {
		if errs[i] != nil || !results[i] {
			t.Fatalf("%s lock ok=%v err=%v, want each job to hold its own lock", job, results[i], errs[i])
		}
	}
	if _, ok, err := csvfallback.TryAcquireRunLock(ctx, client, "job-a"); err != nil || ok {
		t.Fatalf("second job-a lock ok=%v err=%v, want held", ok, err)
	}
}

func TestStartJobIsolatesDryRunAndResetsReplacement(t *testing.T) {
	client, stub := newJobLaneRedis(t)
	ctx := context.Background()
	prevRDB, prevSQS, prevConfig := internalredis.RDB, queue.SQSClient, config.Configs
	internalredis.RDB = client
	queue.SQSClient = &sqs.SQS{} // The replacement has no sendable rows.
	config.Configs.AwsTrustfinCsvSmsQueueUrl = "https://sqs.example/trustfin-csv-sms"
	t.Cleanup(func() {
		internalredis.RDB, queue.SQSClient, config.Configs = prevRDB, prevSQS, prevConfig
	})

	const name = "trustfin-sms-test"
	const bucket = "test-bucket"
	const oldKey = "csvfallback/trustfin-sms/trustfin-sms-test/old.csv"
	const newKey = "csvfallback/trustfin-sms/trustfin-sms-test/new.csv"
	hash, _ := csvfallback.JobRedisKeys(name)
	for field, value := range map[string]string{
		"s3Key": oldKey, "bucket": bucket, "lane": csvfallback.LaneTrustfinSMS, "status": "PAUSED",
		"runId": "live-run", "lastLineNo": "25", "publishedCount": "24", "skippedCount": "1",
	} {
		stub.hset(hash, field, value)
	}
	store := &fakeObjectStore{objects: map[string][]byte{
		bucket + "|" + oldKey: []byte("Process,Phone,Vendor,TemplateReference\ndemo,9876543210,PINNACLE,1234\n"),
		bucket + "|" + newKey: []byte("Process,Phone,Vendor,TemplateReference\ndemo,invalid,PINNACLE,1234\n"),
	}}

	dry, err := csvfallback.StartJob(ctx, csvfallback.StartRequest{JobName: name, DryRun: true, ObjectStore: store})
	if err != nil || dry.JobName == name {
		t.Fatalf("dry run = %+v, err=%v", dry, err)
	}
	waitForJobUnlock(t, client, dry.JobName)
	dry, err = csvfallback.GetJob(ctx, client, dry.JobName, csvfallback.LaneTrustfinSMS)
	if err != nil || dry.Status != csvfallback.JobStatusDone || dry.PublishedCount != 1 || dry.LastLineNo != 1 {
		t.Fatalf("completed dry run = %+v, err=%v", dry, err)
	}
	live, err := csvfallback.GetJob(ctx, client, name, csvfallback.LaneTrustfinSMS)
	if err != nil || live.Status != "PAUSED" || live.RunID != "live-run" || live.LastLineNo != 25 {
		t.Fatalf("live state after dry run = %+v, err=%v", live, err)
	}

	replacement, err := csvfallback.StartJob(ctx, csvfallback.StartRequest{
		JobName: name, S3Key: newKey, Bucket: bucket, ObjectStore: store,
	})
	if err != nil || replacement.RunID == live.RunID || replacement.LastLineNo != 0 || replacement.PublishedCount != 0 {
		t.Fatalf("replacement start = %+v, err=%v", replacement, err)
	}
	waitForJobUnlock(t, client, name)
	replacement, err = csvfallback.GetJob(ctx, client, name, csvfallback.LaneTrustfinSMS)
	if err != nil || replacement.S3Key != newKey || replacement.RunID == live.RunID || replacement.PublishedCount != 0 {
		t.Fatalf("replacement result = %+v, err=%v", replacement, err)
	}
}

func waitForJobUnlock(t *testing.T, client *goredis.Client, jobName string) {
	t.Helper()
	_, lock := csvfallback.JobRedisKeys(jobName)
	deadline := time.Now().Add(2 * time.Second)
	for {
		exists, err := client.Exists(context.Background(), lock).Result()
		if err != nil {
			t.Fatal(err)
		}
		if exists == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s did not finish", jobName)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type jobLaneRedis struct {
	mu      sync.Mutex
	strings map[string]string
	hashes  map[string]map[string]string
}

func newJobLaneRedis(t *testing.T) (*goredis.Client, *jobLaneRedis) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stub := &jobLaneRedis{strings: map[string]string{}, hashes: map[string]map[string]string{}}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go stub.serve(conn)
		}
	}()
	client := goredis.NewClient(&goredis.Options{Addr: listener.Addr().String(), Protocol: 2, DisableIdentity: true})
	t.Cleanup(func() {
		_ = client.Close()
		_ = listener.Close()
	})
	return client, stub
}

func (s *jobLaneRedis) hset(hash, field, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hashes[hash] == nil {
		s.hashes[hash] = map[string]string{}
	}
	s.hashes[hash][field] = value
}

func (s *jobLaneRedis) hget(hash, field string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hashes[hash][field]
}

func (s *jobLaneRedis) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	for {
		args, err := readJobLaneRESP(reader)
		if err != nil {
			return
		}
		s.mu.Lock()
		switch strings.ToUpper(args[0]) {
		case "HGETALL":
			fields := s.hashes[args[1]]
			_, _ = fmt.Fprintf(writer, "*%d\r\n", len(fields)*2)
			for field, value := range fields {
				_, _ = fmt.Fprintf(writer, "$%d\r\n%s\r\n$%d\r\n%s\r\n", len(field), field, len(value), value)
			}
		case "EXISTS":
			if _, exists := s.strings[args[1]]; exists {
				_, _ = writer.WriteString(":1\r\n")
			} else {
				_, _ = writer.WriteString(":0\r\n")
			}
		case "HGET":
			if value, exists := s.hashes[args[1]][args[2]]; exists {
				_, _ = fmt.Fprintf(writer, "$%d\r\n%s\r\n", len(value), value)
			} else {
				_, _ = writer.WriteString("$-1\r\n")
			}
		case "EVALSHA":
			_, _ = writer.WriteString("-NOSCRIPT No matching script\r\n")
		case "EVAL":
			if args[2] == "2" && s.strings[args[3]] == args[5] {
				if s.hashes[args[4]] == nil {
					s.hashes[args[4]] = map[string]string{}
				}
				for i := 6; i < len(args)-1; i += 2 {
					s.hashes[args[4]][args[i]] = args[i+1]
				}
				_, _ = writer.WriteString(":1\r\n")
			} else if args[2] == "1" && s.strings[args[3]] == args[4] {
				if strings.Contains(args[1], "DEL") {
					delete(s.strings, args[3])
				}
				_, _ = writer.WriteString(":1\r\n")
			} else {
				_, _ = writer.WriteString(":0\r\n")
			}
		case "SET":
			nx := false
			for _, opt := range args[3:] {
				if strings.EqualFold(opt, "NX") {
					nx = true
				}
			}
			if _, ok := s.strings[args[1]]; ok && nx {
				_, _ = writer.WriteString("$-1\r\n")
			} else {
				s.strings[args[1]] = args[2]
				_, _ = writer.WriteString("+OK\r\n")
			}
		default:
			_, _ = fmt.Fprintf(writer, "-ERR unsupported %s\r\n", args[0])
		}
		s.mu.Unlock()
		if err := writer.Flush(); err != nil {
			return
		}
	}
}

func readJobLaneRESP(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	var count int
	if _, err := fmt.Sscanf(line, "*%d", &count); err != nil {
		return nil, err
	}
	args := make([]string, count)
	for i := range args {
		line, err = r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		var size int
		if _, err = fmt.Sscanf(line, "$%d", &size); err != nil {
			return nil, err
		}
		value := make([]byte, size+2)
		if _, err = io.ReadFull(r, value); err != nil {
			return nil, err
		}
		args[i] = string(value[:size])
	}
	return args, nil
}
