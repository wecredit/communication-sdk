package consumerServices_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/internal/redis"
	services "github.com/wecredit/communication-sdk/internal/services/consumerServices"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
)

func TestClaimOrSkipMarketingDispatchSkipsBlankLegacyClaim(t *testing.T) {
	client, stub := newMarketingClaimRedis(t)
	prevRDB := redis.RDB
	prevKey := config.Configs.CommIdempotentKey
	redis.RDB = client
	config.Configs.CommIdempotentKey = "test-marketing-claim"
	t.Cleanup(func() {
		redis.RDB = prevRDB
		config.Configs.CommIdempotentKey = prevKey
	})

	data := sdkModels.CommApiRequestBody{
		EventId:     "marketing-77",
		Client:      "wecredit",
		Channel:     "WHATSAPP",
		Mobile:      "7014850582",
		ProcessName: "Offer",
	}
	dedupKey := channelHelper.GenerateMarketingCampaignDedupKey(data)
	stub.setString(dedupKey, data.EventId)
	// Pre-scoping in-flight claim: field exists with blank value (HSetNX "").
	stub.hset(config.Configs.CommIdempotentKey, data.EventId, "")

	skip, dup, txn, errMsg, err := services.ClaimOrSkipMarketingDispatchForTest(data)
	if err != nil {
		t.Fatalf("claimOrSkip: %v", err)
	}
	if !skip || dup {
		t.Fatalf("skip=%v dup=%v, want skip for blank legacy claim", skip, dup)
	}
	if txn != "" || errMsg != "" {
		t.Fatalf("blank legacy terminals = (%q, %q)", txn, errMsg)
	}
	scoped := channelHelper.GenerateRedisKeyForRequest(data)
	if stub.hget(config.Configs.CommIdempotentKey, scoped) != "" || stub.hexists(config.Configs.CommIdempotentKey, scoped) {
		t.Fatalf("scoped claim %q must not be created while legacy blank claim is held", scoped)
	}
}

func newMarketingClaimRedis(t *testing.T) (*goredis.Client, *marketingClaimRedis) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stub := &marketingClaimRedis{
		listener: listener,
		strings:  map[string]string{},
		hashes:   map[string]map[string]string{},
	}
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

type marketingClaimRedis struct {
	listener net.Listener
	mu       sync.Mutex
	strings  map[string]string
	hashes   map[string]map[string]string
}

func (s *marketingClaimRedis) setString(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.strings[key] = value
}

func (s *marketingClaimRedis) hset(hash, field, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hashes[hash] == nil {
		s.hashes[hash] = map[string]string{}
	}
	s.hashes[hash][field] = value
}

func (s *marketingClaimRedis) hget(hash, field string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hashes[hash][field]
}

func (s *marketingClaimRedis) hexists(hash, field string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.hashes[hash][field]
	return ok
}

func (s *marketingClaimRedis) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	for {
		args, err := readMarketingClaimRESP(reader)
		if err != nil {
			return
		}
		s.mu.Lock()
		switch strings.ToUpper(args[0]) {
		case "GET":
			value, ok := s.strings[args[1]]
			if !ok {
				_, _ = writer.WriteString("$-1\r\n")
			} else {
				_, _ = fmt.Fprintf(writer, "$%d\r\n%s\r\n", len(value), value)
			}
		case "HGET":
			value, ok := s.hashes[args[1]][args[2]]
			if !ok {
				_, _ = writer.WriteString("$-1\r\n")
			} else {
				_, _ = fmt.Fprintf(writer, "$%d\r\n%s\r\n", len(value), value)
			}
		case "HSET":
			if s.hashes[args[1]] == nil {
				s.hashes[args[1]] = map[string]string{}
			}
			added := 0
			for i := 2; i+1 < len(args); i += 2 {
				if _, ok := s.hashes[args[1]][args[i]]; !ok {
					added++
				}
				s.hashes[args[1]][args[i]] = args[i+1]
			}
			_, _ = fmt.Fprintf(writer, ":%d\r\n", added)
		case "HSETNX":
			if s.hashes[args[1]] == nil {
				s.hashes[args[1]] = map[string]string{}
			}
			if _, ok := s.hashes[args[1]][args[2]]; ok {
				_, _ = writer.WriteString(":0\r\n")
			} else {
				s.hashes[args[1]][args[2]] = args[3]
				_, _ = writer.WriteString(":1\r\n")
			}
		case "HDEL":
			deleted := 0
			if fields := s.hashes[args[1]]; fields != nil {
				for _, field := range args[2:] {
					if _, ok := fields[field]; ok {
						delete(fields, field)
						deleted++
					}
				}
			}
			_, _ = fmt.Fprintf(writer, ":%d\r\n", deleted)
		default:
			_, _ = fmt.Fprintf(writer, "-ERR unsupported %s\r\n", args[0])
		}
		s.mu.Unlock()
		if err := writer.Flush(); err != nil {
			return
		}
	}
}

func readMarketingClaimRESP(r *bufio.Reader) ([]string, error) {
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
