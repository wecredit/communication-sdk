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
