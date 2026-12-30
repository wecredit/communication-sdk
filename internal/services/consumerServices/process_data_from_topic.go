package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/signal"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sqs"
	goredis "github.com/redis/go-redis/v9"
	"github.com/wecredit/communication-sdk/config"
	"golang.org/x/sync/errgroup"

	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	email "github.com/wecredit/communication-sdk/internal/channels/email"
	ivr "github.com/wecredit/communication-sdk/internal/channels/ivr"
	push "github.com/wecredit/communication-sdk/internal/channels/push"
	rcs "github.com/wecredit/communication-sdk/internal/channels/rcs"
	sms "github.com/wecredit/communication-sdk/internal/channels/sms"
	smsoutcome "github.com/wecredit/communication-sdk/internal/channels/sms/outcome"
	"github.com/wecredit/communication-sdk/internal/channels/whatsapp"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/internal/metrics"
	"github.com/wecredit/communication-sdk/internal/models/awsModels"
	"github.com/wecredit/communication-sdk/internal/models/redisModels"
	"github.com/wecredit/communication-sdk/internal/persistence"
	"github.com/wecredit/communication-sdk/internal/redis"
	dbservices "github.com/wecredit/communication-sdk/internal/services/dbService"
	"github.com/wecredit/communication-sdk/internal/services/monitoring"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/queue"
	sdkServices "github.com/wecredit/communication-sdk/sdk/services"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

type MessageWrapper struct {
	Message                *sqs.Message
	Payload                sdkModels.CommApiRequestBody
	QueueURL               string
	RedriveMaxReceiveCount int
	Visibility             *visibilityGuard
}

const receiveVisibilitySeconds = int64(300)

// asyncAdmissionShortWait is how long a worker may WaitForCapacity before giving
// the shared pool back to healthy channels. asyncAdmissionDeferSeconds is the
// non-zero SQS visibility used instead of Release(0) so saturated-lane messages
// retry later without an immediate reclaim storm.
const (
	asyncAdmissionShortWait    = 2 * time.Second
	asyncAdmissionDeferSeconds = int64(30)
)

var errAsyncAdmissionDeferred = errors.New("async admission deferred")

var (
	visibilityRenewEvery    = 120 * time.Second
	visibilityRenewJitter   = 15 * time.Second
	changeMessageVisibility = func(ctx context.Context, client *sqs.SQS, input *sqs.ChangeMessageVisibilityInput) error {
		_, err := client.ChangeMessageVisibilityWithContext(ctx, input)
		return err
	}
	receiveMessages = func(ctx context.Context, client *sqs.SQS, input *sqs.ReceiveMessageInput) (*sqs.ReceiveMessageOutput, error) {
		return client.ReceiveMessageWithContext(ctx, input)
	}
)

func SetVisibilityHeartbeatForTest(interval, jitter time.Duration, hook func(context.Context, *sqs.SQS, *sqs.ChangeMessageVisibilityInput) error) func() {
	previousInterval := visibilityRenewEvery
	previousJitter := visibilityRenewJitter
	previousHook := changeMessageVisibility
	visibilityRenewEvery = interval
	visibilityRenewJitter = jitter
	changeMessageVisibility = hook
	return func() {
		visibilityRenewEvery = previousInterval
		visibilityRenewJitter = previousJitter
		changeMessageVisibility = previousHook
	}
}

func StartVisibilityGuardForTest(ctx context.Context, queueURL string, message *sqs.Message, lane string) func() {
	guard := startVisibilityGuard(ctx, nil, queueURL, message, lane)
	return guard.Stop
}

func StartVisibilityGuardControlsForTest(ctx context.Context, queueURL string, message *sqs.Message, lane string) (func(), func()) {
	guard := startVisibilityGuard(ctx, nil, queueURL, message, lane)
	return guard.Stop, guard.Release
}

func MessageWrapperWithVisibilityForTest(ctx context.Context, queueURL string, message *sqs.Message, lane string) MessageWrapper {
	return MessageWrapper{Message: message, QueueURL: queueURL, Visibility: startVisibilityGuard(ctx, nil, queueURL, message, lane)}
}

func SetReceiveMessagesForTest(hook func(context.Context, *sqs.SQS, *sqs.ReceiveMessageInput) (*sqs.ReceiveMessageOutput, error)) func() {
	previous := receiveMessages
	receiveMessages = hook
	return func() { receiveMessages = previous }
}

type visibilityGuard struct {
	cancel   context.CancelFunc
	done     chan struct{}
	once     sync.Once
	client   *sqs.SQS
	queueURL string
	message  *sqs.Message
	lane     string
}

func startVisibilityGuard(_ context.Context, client *sqs.SQS, queueURL string, message *sqs.Message, lane string) *visibilityGuard {
	// The heartbeat deliberately outlives the service context. Shutdown drains
	// buffered messages with Release, while a provider call already in progress
	// keeps its visibility until the worker finishes or panics.
	ctx, cancel := context.WithCancel(context.Background())
	guard := &visibilityGuard{
		cancel: cancel, done: make(chan struct{}), client: client,
		queueURL: queueURL, message: message, lane: lane,
	}
	go func() {
		defer close(guard.done)
		for {
			interval := visibilityRenewEvery
			if visibilityRenewJitter > 0 {
				interval += time.Duration(rand.Int63n(int64(visibilityRenewJitter)*2+1)) - visibilityRenewJitter
			}
			timer := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return
			case <-timer.C:
			}
			err := changeMessageVisibility(ctx, client, &sqs.ChangeMessageVisibilityInput{
				QueueUrl: aws.String(queueURL), ReceiptHandle: message.ReceiptHandle,
				VisibilityTimeout: aws.Int64(receiveVisibilitySeconds),
			})
			if err != nil {
				metrics.CountByReason("CommWriteVisibilityExtension", lane, "failed", 1)
				continue
			}
			metrics.CountByReason("CommWriteVisibilityExtension", lane, "extended", 1)
		}
	}()
	return guard
}

func (g *visibilityGuard) Stop() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		g.cancel()
		<-g.done
	})
}

// Release abandons an unacknowledged message and makes it immediately visible.
// It is used for buffered shutdown work and panic recovery; normal completion
// uses Stop because the handler has already deleted or intentionally retained it.
func (g *visibilityGuard) Release() {
	g.setVisibility(0, "released", "failed")
}

// Defer parks an unacknowledged message for seconds without making it immediately
// visible. Used when an async write lane is above high water so the worker can
// serve other channel buffers instead of blocking the shared pool.
func (g *visibilityGuard) Defer(seconds int64) {
	if seconds < 1 {
		seconds = 1
	}
	g.setVisibility(seconds, "deferred", "defer_failed")
}

func (g *visibilityGuard) setVisibility(seconds int64, okReason, failReason string) {
	if g == nil {
		return
	}
	g.once.Do(func() {
		g.cancel()
		<-g.done
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := changeMessageVisibility(ctx, g.client, &sqs.ChangeMessageVisibilityInput{
			QueueUrl: aws.String(g.queueURL), ReceiptHandle: g.message.ReceiptHandle,
			VisibilityTimeout: aws.Int64(seconds),
		})
		if err != nil {
			metrics.CountByReason("CommWriteVisibilityRelease", g.lane, failReason, 1)
			return
		}
		metrics.CountByReason("CommWriteVisibilityRelease", g.lane, okReason, 1)
	})
}

type sqsQueueAttributesAPI interface {
	GetQueueAttributes(*sqs.GetQueueAttributesInput) (*sqs.GetQueueAttributesOutput, error)
}

type sqsRedrivePolicy struct {
	DeadLetterTargetARN string          `json:"deadLetterTargetArn"`
	MaxReceiveCount     json.RawMessage `json:"maxReceiveCount"`
}

type ConsumerQueueRuntime struct {
	URL                    string
	RedriveMaxReceiveCount int
}

type clientBuffer struct {
	ch     chan MessageWrapper
	sendMu sync.Mutex
	closed bool
}

type ClientRoutine struct {
	buffers   map[string]*clientBuffer
	buffersMu sync.RWMutex
	// wake is closed when a channel buffer is created so idle workers rebuild
	// their select. A worker blocked on the first channel would otherwise never
	// observe a buffer added later.
	wake      chan struct{}
	closeOnce sync.Once
	wg        *sync.WaitGroup
	workers   int
}

var (
	clientHandlers = make(map[string]*ClientRoutine)
	clientMux      sync.Mutex
)

const (
	defaultClientWorkers = 5
	defaultClientBuffer  = 100
	maxClientWorkers     = 500
	maxClientBuffer      = 10000
)

func ConsumerQueueURLs() []string {
	seen := make(map[string]struct{})
	urls := make([]string, 0, 8)
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" {
			return
		}
		if _, ok := seen[u]; ok {
			return
		}
		seen[u] = struct{}{}
		urls = append(urls, u)
	}
	// Legacy SNS→SQS priority/non-priority subscription queue.
	add(config.Configs.AwsQueueUrl)
	// WeCredit SMS SQS-direct publish target (validate-client + Send).
	add(config.Configs.AwsWeCreditSmsQueueUrl)
	// Api-engine transactional SMS (isolated from marketing WeCredit SMS).
	add(config.Configs.AwsApiEngineWeCreditSmsQueueUrl)
	add(config.Configs.AwsApiEngineTrustfinSmsQueueUrl)
	// ZapCash SQS-direct publish targets (legacy shared + per-channel).
	add(config.Configs.AwsZapCashQueueUrl)
	add(config.Configs.AwsZapCashWhatsappQueueUrl)
	add(config.Configs.AwsZapCashRcsQueueUrl)
	add(config.Configs.AwsZapCashIvrQueueUrl)
	add(config.Configs.AwsZapCashPushQueueUrl)
	// WeCredit + TrustFin WhatsApp SQS-direct staging target.
	add(config.Configs.AwsWeCreditWhatsappQueueUrl)
	add(config.Configs.AwsTrustfinWhatsappQueueUrl)
	// TrustFin marketing SMS (Pinnacle; TrustFin_Marketing tracking).
	add(config.Configs.AwsTrustfinSmsQueueUrl)
	// CSV Marketing-bypass lanes have their own queues.
	for _, lane := range csvfallback.AllLanes() {
		add(lane.QueueURL())
	}
	return urls
}

// csvFallbackQueueEntries lists every CSV fallback lane queue ENV and its URL.
func csvFallbackQueueEntries() []struct {
	envName string
	url     string
} {
	lanes := csvfallback.AllLanes()
	out := make([]struct {
		envName string
		url     string
	}, 0, len(lanes))
	for _, lane := range lanes {
		out = append(out, struct {
			envName string
			url     string
		}{lane.QueueURLEnvName(), lane.QueueURL()})
	}
	return out
}

// ZapCashDirectQueueURLs lists every configured ZapCash consumer URL (shared +
// per-channel). Used for EventId claim routing and dual-read cutover.
func ZapCashDirectQueueURLs() []string {
	seen := make(map[string]struct{})
	urls := make([]string, 0, 5)
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" {
			return
		}
		if _, ok := seen[u]; ok {
			return
		}
		seen[u] = struct{}{}
		urls = append(urls, u)
	}

	add(config.Configs.AwsZapCashQueueUrl)
	add(config.Configs.AwsZapCashWhatsappQueueUrl)
	add(config.Configs.AwsZapCashRcsQueueUrl)
	add(config.Configs.AwsZapCashIvrQueueUrl)
	add(config.Configs.AwsZapCashPushQueueUrl)
	return urls
}

// ValidateConsumerQueueURLs rejects queue configurations whose distinct
// message contracts cannot be determined from the received queue URL.
func ValidateConsumerQueueURLs() error {
	csvQueues := csvFallbackQueueEntries()
	zapCashURLs := ZapCashDirectQueueURLs()
	for _, zapURL := range zapCashURLs {
		for _, collision := range append([]struct {
			envName string
			url     string
		}{
			{"AWS_QUEUE_URL", config.Configs.AwsQueueUrl},
			{"AWS_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsWeCreditSmsQueueUrl},
			{"AWS_API_ENGINE_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsApiEngineWeCreditSmsQueueUrl},
			{"AWS_API_ENGINE_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsApiEngineTrustfinSmsQueueUrl},
			{"AWS_WECREDIT_WHATSAPP_QUEUE_URL", config.Configs.AwsWeCreditWhatsappQueueUrl},
			{"AWS_TRUSTFIN_WHATSAPP_QUEUE_URL", config.Configs.AwsTrustfinWhatsappQueueUrl},
			{"AWS_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsTrustfinSmsQueueUrl},
		}, csvQueues...) {
			other := strings.TrimSpace(collision.url)
			if other != "" && other == zapURL {
				return fmt.Errorf("ZapCash queue URL %s must differ from %s", zapURL, collision.envName)
			}
		}
	}

	trustfinWA := strings.TrimSpace(config.Configs.AwsTrustfinWhatsappQueueUrl)
	if trustfinWA != "" {
		for _, collision := range append([]struct {
			envName string
			url     string
		}{
			{"AWS_QUEUE_URL", config.Configs.AwsQueueUrl},
			{"AWS_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsWeCreditSmsQueueUrl},
			{"AWS_API_ENGINE_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsApiEngineWeCreditSmsQueueUrl},
			{"AWS_API_ENGINE_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsApiEngineTrustfinSmsQueueUrl},
			{"AWS_WECREDIT_WHATSAPP_QUEUE_URL", config.Configs.AwsWeCreditWhatsappQueueUrl},
			{"AWS_ZAPCASH_QUEUE_URL", config.Configs.AwsZapCashQueueUrl},
			{"AWS_ZAPCASH_WHATSAPP_QUEUE_URL", config.Configs.AwsZapCashWhatsappQueueUrl},
			{"AWS_ZAPCASH_RCS_QUEUE_URL", config.Configs.AwsZapCashRcsQueueUrl},
			{"AWS_ZAPCASH_IVR_QUEUE_URL", config.Configs.AwsZapCashIvrQueueUrl},
			{"AWS_ZAPCASH_PUSH_QUEUE_URL", config.Configs.AwsZapCashPushQueueUrl},
			{"AWS_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsTrustfinSmsQueueUrl},
		}, csvQueues...) {
			other := strings.TrimSpace(collision.url)
			if other != "" && other == trustfinWA {
				return fmt.Errorf("TrustFin WhatsApp queue URL %s must differ from %s", trustfinWA, collision.envName)
			}
		}
	}

	trustfinSMS := strings.TrimSpace(config.Configs.AwsTrustfinSmsQueueUrl)
	if trustfinSMS != "" {
		for _, collision := range append([]struct {
			envName string
			url     string
		}{
			{"AWS_QUEUE_URL", config.Configs.AwsQueueUrl},
			{"AWS_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsWeCreditSmsQueueUrl},
			{"AWS_API_ENGINE_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsApiEngineWeCreditSmsQueueUrl},
			{"AWS_API_ENGINE_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsApiEngineTrustfinSmsQueueUrl},
			{"AWS_WECREDIT_WHATSAPP_QUEUE_URL", config.Configs.AwsWeCreditWhatsappQueueUrl},
			{"AWS_TRUSTFIN_WHATSAPP_QUEUE_URL", config.Configs.AwsTrustfinWhatsappQueueUrl},
			{"AWS_ZAPCASH_QUEUE_URL", config.Configs.AwsZapCashQueueUrl},
			{"AWS_ZAPCASH_WHATSAPP_QUEUE_URL", config.Configs.AwsZapCashWhatsappQueueUrl},
			{"AWS_ZAPCASH_RCS_QUEUE_URL", config.Configs.AwsZapCashRcsQueueUrl},
			{"AWS_ZAPCASH_IVR_QUEUE_URL", config.Configs.AwsZapCashIvrQueueUrl},
			{"AWS_ZAPCASH_PUSH_QUEUE_URL", config.Configs.AwsZapCashPushQueueUrl},
		}, csvQueues...) {
			other := strings.TrimSpace(collision.url)
			if other != "" && other == trustfinSMS {
				return fmt.Errorf("TrustFin SMS queue URL %s must differ from %s", trustfinSMS, collision.envName)
			}
		}
	}

	for _, csvLane := range csvQueues {
		csvURL := strings.TrimSpace(csvLane.url)
		if csvURL == "" {
			continue
		}
		for _, collision := range []struct {
			envName string
			url     string
		}{
			{"AWS_QUEUE_URL", config.Configs.AwsQueueUrl},
			{"AWS_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsWeCreditSmsQueueUrl},
			{"AWS_API_ENGINE_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsApiEngineWeCreditSmsQueueUrl},
			{"AWS_API_ENGINE_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsApiEngineTrustfinSmsQueueUrl},
			{"AWS_WECREDIT_WHATSAPP_QUEUE_URL", config.Configs.AwsWeCreditWhatsappQueueUrl},
			{"AWS_TRUSTFIN_WHATSAPP_QUEUE_URL", config.Configs.AwsTrustfinWhatsappQueueUrl},
			{"AWS_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsTrustfinSmsQueueUrl},
			{"AWS_ZAPCASH_QUEUE_URL", config.Configs.AwsZapCashQueueUrl},
			{"AWS_ZAPCASH_WHATSAPP_QUEUE_URL", config.Configs.AwsZapCashWhatsappQueueUrl},
			{"AWS_ZAPCASH_RCS_QUEUE_URL", config.Configs.AwsZapCashRcsQueueUrl},
			{"AWS_ZAPCASH_IVR_QUEUE_URL", config.Configs.AwsZapCashIvrQueueUrl},
			{"AWS_ZAPCASH_PUSH_QUEUE_URL", config.Configs.AwsZapCashPushQueueUrl},
		} {
			other := strings.TrimSpace(collision.url)
			if other != "" && other == csvURL {
				return fmt.Errorf("%s %s must differ from %s", csvLane.envName, csvURL, collision.envName)
			}
		}
	}

	// Dedicated consumer URLs must be pairwise unique. Equal ZapCash shared vs
	// per-channel values dedupe to one poller and queuePersistenceLane assigns
	// that channel's admission lane (high_water on WA/RCS/IVR/PUSH would block
	// mixed traffic). Trustfin WA must also stay distinct from those ZapCash URLs.
	channelURLs := append([]struct {
		envName string
		url     string
	}{
		{"AWS_QUEUE_URL", config.Configs.AwsQueueUrl},
		{"AWS_WECREDIT_WHATSAPP_QUEUE_URL", config.Configs.AwsWeCreditWhatsappQueueUrl},
		{"AWS_ZAPCASH_QUEUE_URL", config.Configs.AwsZapCashQueueUrl},
		{"AWS_ZAPCASH_WHATSAPP_QUEUE_URL", config.Configs.AwsZapCashWhatsappQueueUrl},
		{"AWS_ZAPCASH_RCS_QUEUE_URL", config.Configs.AwsZapCashRcsQueueUrl},
		{"AWS_ZAPCASH_IVR_QUEUE_URL", config.Configs.AwsZapCashIvrQueueUrl},
		{"AWS_ZAPCASH_PUSH_QUEUE_URL", config.Configs.AwsZapCashPushQueueUrl},
		{"AWS_TRUSTFIN_WHATSAPP_QUEUE_URL", config.Configs.AwsTrustfinWhatsappQueueUrl},
		{"AWS_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsTrustfinSmsQueueUrl},
		{"AWS_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsWeCreditSmsQueueUrl},
		{"AWS_API_ENGINE_WECREDIT_SMS_QUEUE_URL", config.Configs.AwsApiEngineWeCreditSmsQueueUrl},
		{"AWS_API_ENGINE_TRUSTFIN_SMS_QUEUE_URL", config.Configs.AwsApiEngineTrustfinSmsQueueUrl},
	}, csvQueues...)

	seen := make(map[string]string)
	for _, entry := range channelURLs {
		u := strings.TrimSpace(entry.url)
		if u == "" {
			continue
		}

		if other, ok := seen[u]; ok {
			return fmt.Errorf("%s must differ from %s", entry.envName, other)
		}

		seen[u] = entry.envName
	}

	return nil
}

// ValidateApiEngineSMSAuditTargets refuses startup when an api-engine SMS queue
// is configured without the Marketing pool that owns its durable output table.
func ValidateApiEngineSMSAuditTargets() error {
	if strings.TrimSpace(config.Configs.AwsApiEngineTrustfinSmsQueueUrl) != "" && database.DBTrustfinMarketing == nil {
		return fmt.Errorf("AWS_API_ENGINE_TRUSTFIN_SMS_QUEUE_URL is set but TrustFin Marketing DB is not connected (set DB_NAME_TRUSTFIN_MARKETING and dedicated Trustfin Marketing credentials)")
	}
	if strings.TrimSpace(config.Configs.AwsApiEngineWeCreditSmsQueueUrl) != "" && database.DBMarketing == nil {
		return fmt.Errorf("AWS_API_ENGINE_WECREDIT_SMS_QUEUE_URL is set but Marketing DB is not connected")
	}
	return nil
}

// ValidateTrustfinSMSTrackingTarget refuses startup when the TrustFin SMS queue
// is configured without the TrustFin Marketing pool that owns its tracking table.
func ValidateTrustfinSMSTrackingTarget() error {
	if strings.TrimSpace(config.Configs.AwsTrustfinSmsQueueUrl) != "" && database.DBTrustfinMarketing == nil {
		return fmt.Errorf("AWS_TRUSTFIN_SMS_QUEUE_URL is set but TrustFin Marketing DB is not connected (set DB_NAME_TRUSTFIN_MARKETING and dedicated Trustfin Marketing credentials)")
	}
	return nil
}

func LoadWhatsappRedriveMaxReceiveCount(client sqsQueueAttributesAPI, queueURL string) (int, error) {
	if client == nil {
		return 0, fmt.Errorf("SQS client is not initialized")
	}

	queueURL = strings.TrimSpace(queueURL)
	if queueURL == "" {
		return 0, fmt.Errorf("WhatsApp queue URL is required")
	}

	result, err := client.GetQueueAttributes(&sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(queueURL),
		AttributeNames: []*string{aws.String("RedrivePolicy")},
	})

	if err != nil {
		return 0, fmt.Errorf("get WhatsApp queue redrive policy: %w", err)
	}

	if result == nil || result.Attributes == nil {
		return 0, fmt.Errorf("WhatsApp queue redrive policy is missing")
	}

	return ParseRedriveMaxReceiveCount(aws.StringValue(result.Attributes["RedrivePolicy"]))
}

func ParseRedriveMaxReceiveCount(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, fmt.Errorf("WhatsApp queue redrive policy is missing")
	}

	var policy sqsRedrivePolicy
	if err := json.Unmarshal([]byte(raw), &policy); err != nil {
		return 0, fmt.Errorf("parse WhatsApp queue redrive policy: %w", err)
	}

	if strings.TrimSpace(policy.DeadLetterTargetARN) == "" {
		return 0, fmt.Errorf("WhatsApp queue redrive policy has no dead-letter target")
	}

	maxReceiveCount, err := parseRedriveMaxReceiveCountValue(policy.MaxReceiveCount)
	if err != nil || maxReceiveCount < 1 {
		return 0, fmt.Errorf("WhatsApp queue redrive policy has invalid maxReceiveCount")
	}

	return maxReceiveCount, nil
}

// parseRedriveMaxReceiveCountValue accepts AWS RedrivePolicy shapes where
// maxReceiveCount is either a JSON number (5) or a JSON string ("5").
func parseRedriveMaxReceiveCountValue(raw json.RawMessage) (int, error) {
	if len(raw) == 0 {
		return 0, fmt.Errorf("missing maxReceiveCount")
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, fmt.Errorf("missing maxReceiveCount")
	}

	if trimmed[0] == '"' {
		var asString string
		if err := json.Unmarshal(raw, &asString); err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSpace(asString))
	}

	var asNumber int
	if err := json.Unmarshal(raw, &asNumber); err != nil {
		return 0, err
	}

	return asNumber, nil
}

func isMarketingWhatsappConsumerQueueURL(url, wecreditWhatsappQueueURL string) bool {
	url = strings.TrimSpace(url)
	if url == "" {
		return false
	}

	if wecreditWhatsappQueueURL != "" && strings.EqualFold(url, strings.TrimSpace(wecreditWhatsappQueueURL)) {
		return true
	}

	trustfin := strings.TrimSpace(config.Configs.AwsTrustfinWhatsappQueueUrl)
	if trustfin != "" && strings.EqualFold(url, trustfin) {
		return true
	}

	if lane, ok := csvfallback.LaneFromQueueURL(url); ok && lane.IsWhatsApp() {
		return true
	}
	return false
}

// PrepareConsumerQueues validates queue URLs and redrive policies for WhatsApp
// and ZapCash direct queues (force-ACK uses maxReceiveCount−1).
func PrepareConsumerQueues(client sqsQueueAttributesAPI, queueURLs []string, whatsappQueueURL string) []ConsumerQueueRuntime {
	runtimes := make([]ConsumerQueueRuntime, 0, len(queueURLs))
	whatsappQueueURL = strings.TrimSpace(whatsappQueueURL)
	zapCashURLs := make(map[string]struct{})
	for _, z := range ZapCashDirectQueueURLs() {
		zapCashURLs[z] = struct{}{}
	}
	// Non-WhatsApp CSV lanes need their real maxReceiveCount for the near-DLQ
	// force-ACK; WhatsApp CSV lanes are validated on the branch above.
	for _, lane := range csvfallback.AllLanes() {
		if q := strings.TrimSpace(lane.QueueURL()); q != "" && !lane.IsWhatsApp() {
			zapCashURLs[q] = struct{}{}
		}
	}

	for _, rawURL := range queueURLs {
		url := strings.TrimSpace(rawURL)
		if url == "" {
			continue
		}

		runtime := ConsumerQueueRuntime{URL: url}
		if isMarketingWhatsappConsumerQueueURL(url, whatsappQueueURL) {
			maxReceiveCount, err := LoadWhatsappRedriveMaxReceiveCount(client, url)
			if err != nil {
				utils.Error(fmt.Errorf("WhatsApp consumer disabled: %v", err))
				laneClient, laneChannel := queuePersistenceLane(url)
				metrics.CountByReason("MarketingWhatsappQueueConfigError", strings.TrimSpace(laneClient+"-"+laneChannel), "invalid_redrive_policy", 1)
				continue
			}

			runtime.RedriveMaxReceiveCount = maxReceiveCount
			utils.Info(fmt.Sprintf("validated WhatsApp SQS redrive policy queue=%s maxReceiveCount=%d", url, maxReceiveCount))
		} else if _, isZap := zapCashURLs[url]; isZap {
			maxReceiveCount, err := LoadWhatsappRedriveMaxReceiveCount(client, url)
			if err != nil {
				// Do not disable ZapCash consume; force-ACK falls back to 10.
				utils.Warn(fmt.Sprintf("ZapCash queue %s redrive policy unavailable: %v; force-ACK default maxReceiveCount=10", url, err))
				runtime.RedriveMaxReceiveCount = 10
			} else {
				runtime.RedriveMaxReceiveCount = maxReceiveCount
				utils.Info(fmt.Sprintf("validated ZapCash SQS redrive policy queue=%s maxReceiveCount=%d", url, maxReceiveCount))
			}
		}

		runtimes = append(runtimes, runtime)
	}

	return runtimes
}

// ShouldForceAckSealedZapCash is true at maxReceiveCount−1 so a sealed claim with
// unfinished Core audit repair deletes SQS instead of burning into the DLQ.
func ShouldForceAckSealedZapCash(msg *sqs.Message, redriveMaxReceiveCount int) bool {
	if redriveMaxReceiveCount < 1 {
		redriveMaxReceiveCount = 10
	}

	if redriveMaxReceiveCount < 2 {
		return false
	}

	return approximateReceiveCount(msg) >= redriveMaxReceiveCount-1
}

// logForceAckSealedZapCashNearDLQ meters DLQ-containment force-ACKs. Sealed
// accepts can leave Core Input/Output permanently missing until repair/backfill.
func logForceAckSealedZapCashNearDLQ(msg *sqs.Message, data sdkModels.CommApiRequestBody, reason string, redriveMaxReceiveCount int) {
	if redriveMaxReceiveCount < 1 {
		redriveMaxReceiveCount = 10
	}
	utils.Warn(fmt.Sprintf(
		"[Client:%s CommId:%s Channel:%s] force-ACK sealed near DLQ threshold reason=%s receiveCount=%d maxReceiveCount=%d (Core audit may be missing; repair/backfill required)",
		data.Client, data.CommId, data.Channel, reason,
		approximateReceiveCount(msg), redriveMaxReceiveCount,
	))
	metrics.ValueByChannel("ZapCashForceAckNearDLQ", "Count", data.Client, data.Channel, 1)
}

// ConsumerService long-polls every configured SDK work queue and routes into shared
// per-client worker pools. Each work item carries its originating queue URL so
// DeleteMessage targets the queue the message was received from.
// AWS_ZAPCASH_QUEUE_URL (ZapCash SMS direct) when set.
func ConsumerService(_ string) {
	if err := ValidateConsumerQueueURLs(); err != nil {
		utils.Error(err)
		return
	}
	if err := ValidateApiEngineSMSAuditTargets(); err != nil {
		utils.Error(err)
		return
	}
	if err := ValidateTrustfinSMSTrackingTarget(); err != nil {
		utils.Error(err)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())

	go handleShutdown(cancel)
	if err := persistence.Start(ctx); err != nil {
		// Async flags remain effectively off when writers cannot start; the
		// synchronous persistence path continues unchanged.
		utils.Error(fmt.Errorf("commwrite writers disabled: %v", err))
	}
	defer func() {
		cancel()
		persistence.Wait()
	}()

	channelHelper.ApplyCommSendPause(config.Configs.CommSendPause)

	queueURLs := ConsumerQueueURLs()
	if len(queueURLs) == 0 {
		utils.Error(fmt.Errorf("no SQS queue URLs configured (set AWS_QUEUE_URL and/or AWS_WECREDIT_SMS_QUEUE_URL and/or AWS_ZAPCASH_QUEUE_URL)"))
		return
	}
	for _, runtime := range PrepareConsumerQueues(queue.SQSClient, queueURLs, config.Configs.AwsWeCreditWhatsappQueueUrl) {
		url := runtime.URL
		utils.Info(fmt.Sprintf("starting communication SQS consumer for queue: %s", url))
		go pollCommunicationQueue(ctx, url, runtime.RedriveMaxReceiveCount)
	}

	<-ctx.Done()
	utils.Warn("Context cancelled. Shutting down all client handlers.")
	clientMux.Lock()
	handlers := make([]*ClientRoutine, 0, len(clientHandlers))
	clients := make([]string, 0, len(clientHandlers))
	for client, handler := range clientHandlers {
		handler.closeOnce.Do(handler.closeBuffers)
		delete(clientHandlers, client)
		handlers = append(handlers, handler)
		clients = append(clients, client)
	}
	clientMux.Unlock()
	for i, handler := range handlers {
		handler.wg.Wait()
		utils.Info(fmt.Sprintf("Gracefully shut down handler for client: %s", clients[i]))
	}
}

func pollCommunicationQueue(ctx context.Context, queueURL string, redriveMaxReceiveCount int) {
	pauseClient, pauseChannel := queuePersistenceLane(queueURL)
	lane := strings.Trim(strings.ToLower(pauseClient+":"+pauseChannel), ":")
	if lane == "" {
		lane = "unclassified"
	}
	// CSV queues write the csvfallback Tech stream, so live Core/Marketing
	// stream backlog must not stop the fallback that covers their outage.
	admissionClient, admissionChannel := pauseClient, pauseChannel
	if csvLane, ok := csvfallback.LaneFromQueueURL(queueURL); ok {
		admissionClient, admissionChannel = csvfallback.AsyncClient, csvLane.AsyncChannel
	}
	for {
		if pause := channelHelper.SendPauseDecision(pauseClient, pauseChannel, ""); pause.PausePoll {
			utils.Warn(fmt.Sprintf(
				"COMM_SEND_PAUSE poll stopped lane=%s reason=%s",
				lane, pause.Reason,
			))
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}

		if admissionClient != "" && marketingAsyncActive(admissionClient, admissionChannel) {
			if err := persistence.WaitForCapacity(ctx, admissionClient, admissionChannel); err != nil {
				return
			}
		}

		result, err := receiveMessages(ctx, queue.SQSClient, &sqs.ReceiveMessageInput{
			QueueUrl:            aws.String(queueURL),
			MaxNumberOfMessages: aws.Int64(10),
			WaitTimeSeconds:     aws.Int64(10),
			VisibilityTimeout:   aws.Int64(receiveVisibilitySeconds),
			AttributeNames:      []*string{aws.String("ApproximateReceiveCount"), aws.String("SentTimestamp")},
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			utils.Error(fmt.Errorf("error receiving messages from %s: %v", queueURL, err))
			continue
		}

		if len(result.Messages) == 0 {
			continue
		}

		utils.Debug(fmt.Sprintf("[Consumer] Received %d messages from queue %s", len(result.Messages), queueURL))
		guards := make([]*visibilityGuard, len(result.Messages))
		for index, msg := range result.Messages {
			guards[index] = startVisibilityGuard(ctx, queue.SQSClient, queueURL, msg, lane)
		}

		if admissionClient != "" && marketingAsyncActive(admissionClient, admissionChannel) {
			if err := persistence.WaitForCapacity(ctx, admissionClient, admissionChannel); err != nil {
				for _, guard := range guards {
					guard.Release()
				}
				return
			}
		}

		for index, msg := range result.Messages {
			routeMessageToClient(ctx, msg, queueURL, redriveMaxReceiveCount, guards[index])
		}
	}
}

func PollCommunicationQueueForTest(ctx context.Context, queueURL string) {
	pollCommunicationQueue(ctx, queueURL, 0)
}

func queuePersistenceLane(queueURL string) (string, string) {
	queueURL = strings.TrimSpace(queueURL)
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsWeCreditSmsQueueUrl) {
		return "wecredit", "sms"
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsApiEngineWeCreditSmsQueueUrl) {
		return channelHelper.InventoryAPIEngineWeCredit, "sms"
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsApiEngineTrustfinSmsQueueUrl) {
		return channelHelper.InventoryAPIEngineTrustfin, "sms"
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsWeCreditWhatsappQueueUrl) {
		return "wecredit", "whatsapp"
	}
	if lane, ok := csvfallback.LaneFromQueueURL(queueURL); ok {
		return strings.ToLower(lane.Client), strings.ToLower(lane.Channel)
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsTrustfinWhatsappQueueUrl) {
		return "trustfin", "whatsapp"
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsTrustfinSmsQueueUrl) {
		return "trustfin", "sms"
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsZapCashWhatsappQueueUrl) {
		return "zapcash", "whatsapp"
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsZapCashRcsQueueUrl) {
		return "zapcash", "rcs"
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsZapCashIvrQueueUrl) {
		return "zapcash", "ivr"
	}
	if queueURL != "" && queueURL == strings.TrimSpace(config.Configs.AwsZapCashPushQueueUrl) {
		return "zapcash", "push"
	}
	// Shared ZapCash queue mixes channels; admission stays per-message in handlers.
	return "", ""
}

func QueuePersistenceLaneForTest(queueURL string) (string, string) {
	return queuePersistenceLane(queueURL)
}

// QueueLaneRejectsClient is true when the queue has a dedicated lane client and
// the payload Client does not match it (Trustfin/WeCredit/ZapCash/api-engine queues).
// Api-engine lanes are inventory clients (`api-engine-*`); wire payload clients
// `wecredit` / `trustfin` are accepted on the matching inventory lane.
func QueueLaneRejectsClient(queueURL, client string) bool {
	laneClient, _ := queuePersistenceLane(queueURL)
	return laneClient != "" && !laneMatchesPayloadClient(laneClient, client)
}

// QueueLaneRejectsApiEngineSource is true when an api-engine SMS queue receives a
// payload whose Source is not apiengine (blocks misrouted marketing traffic).
func QueueLaneRejectsApiEngineSource(queueURL, source string) bool {
	return QueueLaneRejectsApiEnginePayload(queueURL, source, variables.SMS)
}

// QueueLaneRejectsApiEnginePayload is true when an api-engine SMS queue receives a
// non-apiengine Source or a non-SMS Channel (queues are SMS-only).
func QueueLaneRejectsApiEnginePayload(queueURL, source, channel string) bool {
	laneClient, _ := queuePersistenceLane(queueURL)
	switch strings.ToLower(strings.TrimSpace(laneClient)) {
	case channelHelper.InventoryAPIEngineWeCredit, channelHelper.InventoryAPIEngineTrustfin:
		if !channelHelper.IsApiEngineSource(source) {
			return true
		}
		return !strings.EqualFold(strings.TrimSpace(channel), variables.SMS)
	default:
		return false
	}
}

// laneMatchesPayloadClient accepts an exact lane match, or the wire client that
// maps onto an api-engine inventory lane (templates/Vendors stay on wire Client).
func laneMatchesPayloadClient(laneClient, payloadClient string) bool {
	lane := strings.ToLower(strings.TrimSpace(laneClient))
	client := strings.ToLower(strings.TrimSpace(payloadClient))
	if lane == "" {
		return true
	}
	if client == lane {
		return true
	}
	switch lane {
	case channelHelper.InventoryAPIEngineWeCredit:
		return client == variables.WeCredit || client == ""
	case channelHelper.InventoryAPIEngineTrustfin:
		return client == variables.TrustFin
	default:
		return false
	}
}

// QueueLaneRejectsCsvFallbackSource is true when a dedicated CSV fallback queue
// receives a payload whose Source is not csvfallback (must not take marketing path).
func QueueLaneRejectsCsvFallbackSource(queueURL, source string) bool {
	if _, ok := csvfallback.LaneFromQueueURL(queueURL); !ok {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(source), "csvfallback")
}

// QueueLaneRejectsCsvFallbackPayload enforces the dedicated queue and row identity.
func QueueLaneRejectsCsvFallbackPayload(queueURL string, data sdkModels.CommApiRequestBody) bool {
	lane, dedicated := csvfallback.LaneFromQueueURL(queueURL)
	isCSV := strings.EqualFold(strings.TrimSpace(data.Source), csvfallback.Source)
	if !dedicated {
		return isCSV
	}
	return QueueLaneRejectsCsvFallbackSource(queueURL, data.Source) ||
		!strings.EqualFold(strings.TrimSpace(data.Channel), lane.Channel) ||
		data.SourceRowId <= 0 || !channelHelper.IsCsvFallbackCampaignRequest(data)
}

// QueueLaneRejectsTrustfinSMSPayload is true when the TrustFin SMS queue receives
// anything other than nurture marketing SMS (Source=marketing, Channel=SMS).
func QueueLaneRejectsTrustfinSMSPayload(queueURL, source, channel string) bool {
	smsURL := strings.TrimSpace(config.Configs.AwsTrustfinSmsQueueUrl)
	if smsURL == "" || strings.TrimSpace(queueURL) != smsURL {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(source), "marketing") ||
		!strings.EqualFold(strings.TrimSpace(channel), variables.SMS)
}

// queueClientMismatchRedisAction reports whether a queue-client mismatch may
// terminal a Redis claim for the payload client. Always false: GenerateRedisKeyForRequest
// scopes blank Client to wecredit, so writing "queue client mismatch" would poison
// marketing-{id}_wecredit_{channel} and suppress the real WeCredit send until FlushAll.
// The returned key is diagnostic only (the field that would have been poisoned).
func queueClientMismatchRedisAction(data sdkModels.CommApiRequestBody) (write bool, diagnosticKey string) {
	return false, channelHelper.GenerateRedisKeyForRequest(data)
}

// QueueClientMismatchRedisActionForTest exposes queueClientMismatchRedisAction.
func QueueClientMismatchRedisActionForTest(data sdkModels.CommApiRequestBody) (write bool, diagnosticKey string) {
	return queueClientMismatchRedisAction(data)
}

// refuseQueueClientMismatch deletes a mismatched SQS message without touching Redis
// claims derived from the payload Client (cross-client claim poisoning).
func refuseQueueClientMismatch(ctx context.Context, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, data sdkModels.CommApiRequestBody) (bool, bool) {
	laneClient, _ := queuePersistenceLane(queueURL)
	writeRedis, poisonKey := queueClientMismatchRedisAction(data)
	utils.Error(fmt.Errorf(
		"[Client:%s CommId:%s Channel:%s] queue lane expects client %q but payload client is %q; refusing send (redis_write=%v poison_key=%s)",
		data.Client, data.CommId, data.Channel, laneClient, data.Client, writeRedis, poisonKey,
	))

	releaseZapCashClaimIfUnsent(data, queueURL, false)
	if writeRedis {
		_ = channelHelper.UpdateRedisErrorMessage(data, "queue client mismatch")
	}
	deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if !deleted {
		utils.Error(fmt.Errorf("failed to delete queue client mismatch message: %v", err))
	}
	return true, deleted
}

// refuseQueueCsvFallbackSourceMismatch deletes a message with the wrong CSV queue contract
// without marketing / SdkWhatsapp writes (lane isolation).
func refuseQueueCsvFallbackSourceMismatch(ctx context.Context, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, data sdkModels.CommApiRequestBody) (bool, bool) {
	utils.Error(fmt.Errorf(
		"[Client:%s CommId:%s EventId:%s] invalid CSV fallback queue payload with source %q; refusing send",
		data.Client, data.CommId, data.EventId, data.Source,
	))
	deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if !deleted {
		utils.Error(fmt.Errorf("failed to delete csvfallback source mismatch message: %v", err))
	}

	return true, deleted
}

// refuseQueueTrustfinSMSPayloadMismatch deletes a non-marketing or non-SMS payload
// on the TrustFin SMS lane without writing Redis claims.
func refuseQueueTrustfinSMSPayloadMismatch(ctx context.Context, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, data sdkModels.CommApiRequestBody) (bool, bool) {
	utils.Error(fmt.Errorf(
		"[Client:%s CommId:%s Channel:%s Source:%s] trustfin SMS queue requires Source=marketing and Channel=SMS; refusing send",
		data.Client, data.CommId, data.Channel, data.Source,
	))
	deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if !deleted {
		utils.Error(fmt.Errorf("failed to delete trustfin SMS Source/Channel mismatch message: %v", err))
	}

	return true, deleted
}

// refuseQueueApiEngineSourceMismatch deletes non-apiengine or non-SMS payloads on
// api-engine SMS lanes without writing Redis claims (same poisoning rule as client mismatch).
func refuseQueueApiEngineSourceMismatch(ctx context.Context, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, data sdkModels.CommApiRequestBody) (bool, bool) {
	laneClient, _ := queuePersistenceLane(queueURL)
	utils.Error(fmt.Errorf(
		"[Client:%s CommId:%s Channel:%s Source:%s] api-engine SMS lane %q requires Source=apiengine and Channel=SMS; refusing send",
		data.Client, data.CommId, data.Channel, data.Source, laneClient,
	))

	releaseZapCashClaimIfUnsent(data, queueURL, false)
	deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if !deleted {
		utils.Error(fmt.Errorf("failed to delete api-engine Source/Channel mismatch message: %v", err))
	}
	return true, deleted
}

// EnsureAsyncAdmissionOrDeferForTest exposes ensureAsyncAdmissionOrDefer for tests.
func EnsureAsyncAdmissionOrDeferForTest(ctx context.Context, client, channel string, guard *visibilityGuard) error {
	return ensureAsyncAdmissionOrDefer(ctx, client, channel, guard)
}

// AsyncAdmissionDeferSecondsForTest returns the deferred visibility used when a
// lane stays above high water after the short wait.
func AsyncAdmissionDeferSecondsForTest() int64 { return asyncAdmissionDeferSeconds }

// ensureAsyncAdmissionOrDefer lets a worker proceed when the async write lane
// can accept. On sustained high water it Defers the SQS message (non-zero
// visibility) and returns errAsyncAdmissionDeferred so the shared client pool
// is not pinned on one saturated channel. Release(0) is only used on shutdown.
//
// CanAccept is advisory: the Redis capped XADD remains the hard stream limit.
func ensureAsyncAdmissionOrDefer(ctx context.Context, client, channel string, guard *visibilityGuard) error {
	if err := persistence.CanAccept(ctx, client, channel); err == nil {
		return nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, asyncAdmissionShortWait)
	defer cancel()
	if err := waitForAsyncAdmissionCapacity(waitCtx, client, channel); err == nil {
		return nil
	}
	if ctx.Err() != nil {
		guard.Release()
		return ctx.Err()
	}

	guard.Defer(asyncAdmissionDeferSeconds)
	utils.Warn(fmt.Sprintf(
		"async admission deferred client=%s channel=%s visibility_sec=%d",
		strings.TrimSpace(client), strings.TrimSpace(channel), asyncAdmissionDeferSeconds,
	))
	return errAsyncAdmissionDeferred
}

func waitForAsyncAdmissionCapacity(ctx context.Context, client, channel string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := persistence.CanAccept(ctx, client, channel); err == nil {
			return nil
		}
		if err := persistence.WaitForCapacity(ctx, client, channel); err != nil {
			return err
		}
	}
}

func routeMessageToClient(ctx context.Context, msg *sqs.Message, queueURL string, redriveMaxReceiveCount int, guard *visibilityGuard) {
	defer func() {
		if r := recover(); r != nil {
			guard.Release()
			utils.Error(fmt.Errorf("panic recovered in routeMessageToClient: %v", r))
		}
	}()

	data, err := parseSQSCommPayload(*msg.Body)
	if err != nil {
		guard.Stop()
		utils.Error(fmt.Errorf("failed to parse SQS message body: %v", err))
		if _, delErr := deleteMessage(ctx, queue.SQSClient, queueURL, msg, sdkModels.CommApiRequestBody{}); delErr != nil {
			utils.Error(fmt.Errorf("failed to delete unparseable SQS message: %v", delErr))
		}
		return
	}

	// Runtime pool identity uses InventoryClient so Source=apiengine SMS gets
	// separate worker budgets (`api-engine-wecredit` / `api-engine-trustfin`)
	// from marketing wire clients. Template/vendor resolve still uses wire Client.
	if strings.TrimSpace(data.Client) == "" && !channelHelper.IsApiEngineSource(data.Source) {
		guard.Stop()
		utils.Warn("Empty client found in payload. Skipping.")
		if _, delErr := deleteMessage(ctx, queue.SQSClient, queueURL, msg, data); delErr != nil {
			utils.Error(fmt.Errorf("failed to delete SQS message with empty client: %v", delErr))
		}
		return
	}
	client := channelHelper.InventoryClient(data.Client, data.Source)

	// SMS and WhatsApp share one client pool, but each channel has its own
	// bounded buffer. Workers select across the buffers, so an idle channel
	// does not reserve any part of the shared worker budget.
	poolKey := ClientPoolKey(client)

	clientMux.Lock()
	handler, exists := clientHandlers[poolKey]
	if !exists {
		workerCount := ClientSharedWorkerCount(client)
		handler = NewClientRoutine(workerCount)
		// Workers call receive immediately. Ensure their first select includes
		// this channel; otherwise a worker scheduled before buffer creation can
		// block forever on ctx.Done() and leave the queue poller back-pressured.
		bufferSize := boundedConsumerConfigInt(config.Configs.ConsumerClientBufferSize, defaultClientBuffer, maxClientBuffer)
		handler.BufferFor(data.Channel, channelBufferCapacity(data.Channel, bufferSize))
		clientHandlers[poolKey] = handler

		for i := 0; i < handler.workers; i++ {
			handler.wg.Add(1)
			go startClientWorker(ctx, poolKey, handler, queue.SQSClient, handler.wg)
		}
		utils.Info(fmt.Sprintf("Started %d workers for pool: %s", handler.workers, poolKey))
	}
	bufferSize := boundedConsumerConfigInt(config.Configs.ConsumerClientBufferSize, defaultClientBuffer, maxClientBuffer)
	handler.BufferFor(data.Channel, channelBufferCapacity(data.Channel, bufferSize))
	clientMux.Unlock()

	if !handler.Enqueue(ctx, data.Channel, MessageWrapper{
		Message:                msg,
		Payload:                data,
		QueueURL:               queueURL,
		RedriveMaxReceiveCount: redriveMaxReceiveCount,
		Visibility:             guard,
	}) {
		guard.Release()
	}
}

// parseSQSCommPayload accepts SNS→SQS envelopes (legacy) or raw CommApiRequestBody JSON (SQS-direct).
func parseSQSCommPayload(body string) (sdkModels.CommApiRequestBody, error) {
	var data sdkModels.CommApiRequestBody

	var snsWrapper awsModels.SnsMessageWrapper
	if err := json.Unmarshal([]byte(body), &snsWrapper); err == nil && strings.TrimSpace(snsWrapper.Message) != "" {
		if err := json.Unmarshal([]byte(snsWrapper.Message), &data); err != nil {
			return data, fmt.Errorf("inner SNS message: %w", err)
		}
		return data, nil
	}

	if err := json.Unmarshal([]byte(body), &data); err != nil {
		return data, err
	}
	if strings.TrimSpace(data.Client) == "" && strings.TrimSpace(data.Channel) == "" {
		return data, fmt.Errorf("unrecognized SQS body (not SNS envelope or CommApiRequestBody)")
	}
	return data, nil
}

// ClientChannelPoolKey is retained for channel-specific configuration/tests.
// Runtime workers use ClientPoolKey so channels share capacity.
func ClientChannelPoolKey(client, channel string) string {
	client = strings.ToLower(strings.TrimSpace(client))
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel == "" {
		channel = "default"
	}
	return client + "|" + channel
}

// ClientPoolKey identifies the shared runtime worker pool for a client.
func ClientPoolKey(client string) string {
	return strings.ToLower(strings.TrimSpace(client))
}

// ClientSharedWorkerCount returns the total worker budget shared by SMS and
// WhatsApp for a client. Explicit channel overrides are additive: a 50/50
// configuration creates one 100-worker pool, not two isolated 50-worker pools.
// If no channel overrides are configured for the client, the legacy client
// worker setting remains the fallback.
func ClientSharedWorkerCount(client string) int {
	client = strings.ToLower(strings.TrimSpace(client))
	total := 0
	configured := false

	for _, entry := range strings.Split(config.Configs.ConsumerChannelWorkerOverrides, ",") {
		parts := strings.Split(strings.TrimSpace(entry), ":")
		if len(parts) != 3 || !strings.EqualFold(strings.TrimSpace(parts[0]), client) {
			continue
		}
		workers, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil || workers < 1 {
			continue
		}
		configured = true
		total += workers
	}

	if configured {
		if total > maxClientWorkers {
			return maxClientWorkers
		}
		return total
	}

	return ClientWorkerCount(client)
}

// ClientChannelWorkerCount resolves CONSUMER_CHANNEL_WORKER_OVERRIDES
// (client:channel:n), then the broad SMS/WhatsApp channel setting, then
// CONSUMER_CLIENT_WORKER_OVERRIDES (client:n), then default.
func ClientChannelWorkerCount(client, channel string) int {
	client = strings.ToLower(strings.TrimSpace(client))
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel != "" {
		want := client + ":" + channel
		for _, entry := range strings.Split(config.Configs.ConsumerChannelWorkerOverrides, ",") {
			parts := strings.Split(strings.TrimSpace(entry), ":")
			if len(parts) != 3 {
				continue
			}

			key := strings.ToLower(strings.TrimSpace(parts[0])) + ":" + strings.ToLower(strings.TrimSpace(parts[1]))
			if key != want {
				continue
			}

			value, err := strconv.Atoi(strings.TrimSpace(parts[2]))
			if err == nil && value > 0 && value <= maxClientWorkers {
				return value
			}
		}
	}

	var channelWorkers string
	switch channel {
	case strings.ToLower(variables.SMS):
		channelWorkers = config.Configs.SMSWorkers
	case strings.ToLower(variables.WhatsApp):
		channelWorkers = config.Configs.WhatsAppWorkers
	}

	if workers := boundedConsumerConfigInt(channelWorkers, 0, maxClientWorkers); workers > 0 {
		return workers
	}

	return ClientWorkerCount(client)
}

func ClientWorkerCount(client string) int {
	workers := boundedConsumerConfigInt(config.Configs.ConsumerDefaultClientWorkers, defaultClientWorkers, maxClientWorkers)
	client = strings.ToLower(strings.TrimSpace(client))
	for _, entry := range strings.Split(config.Configs.ConsumerClientWorkerOverrides, ",") {
		parts := strings.SplitN(strings.TrimSpace(entry), ":", 2)
		if len(parts) != 2 || !strings.EqualFold(strings.TrimSpace(parts[0]), client) {
			continue
		}
		value, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err == nil && value > 0 && value <= maxClientWorkers {
			return value
		}
	}
	return workers
}

func boundedConsumerConfigInt(raw string, fallback, maximum int) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < 1 {
		return fallback
	}
	if value > maximum {
		return maximum
	}
	return value
}

// ClientChannelBufferKey normalizes the channel name used to isolate pending
// message buffers within a shared client worker pool.
func ClientChannelBufferKey(channel string) string {
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel == "" {
		return "default"
	}
	return channel
}

func channelBufferCapacity(channel string, totalBufferSize int) int {
	key := ClientChannelBufferKey(channel)
	if key == strings.ToLower(variables.SMS) || key == strings.ToLower(variables.WhatsApp) {
		// Preserve the existing aggregate client buffer when both primary
		// channels are present: e.g. configured 200 becomes 100 + 100.
		if totalBufferSize > 1 {
			return (totalBufferSize + 1) / 2
		}
	}
	return totalBufferSize
}

func NewClientRoutine(workers int) *ClientRoutine {
	return &ClientRoutine{
		buffers: make(map[string]*clientBuffer),
		wake:    make(chan struct{}),
		wg:      &sync.WaitGroup{},
		workers: workers,
	}
}

func (handler *ClientRoutine) BufferFor(channel string, bufferSize int) *clientBuffer {
	key := ClientChannelBufferKey(channel)
	handler.buffersMu.Lock()
	defer handler.buffersMu.Unlock()
	if buffer, ok := handler.buffers[key]; ok {
		return buffer
	}
	buffer := &clientBuffer{ch: make(chan MessageWrapper, bufferSize)}
	handler.buffers[key] = buffer
	handler.wakeWaiters()
	return buffer
}

// wakeWaiters must be called with buffersMu held for write.
func (handler *ClientRoutine) wakeWaiters() {
	if handler.wake != nil {
		close(handler.wake)
	}
	handler.wake = make(chan struct{})
}

func (handler *ClientRoutine) Enqueue(ctx context.Context, channel string, message MessageWrapper) bool {
	// Keep the potentially blocking send out of clientMux. A full SMS buffer
	// must not block WhatsApp handler lookup or buffer creation.
	handler.buffersMu.RLock()
	buffer := handler.buffers[ClientChannelBufferKey(channel)]
	handler.buffersMu.RUnlock()
	if buffer != nil {
		buffer.sendMu.Lock()
		defer buffer.sendMu.Unlock()
		if !buffer.closed {
			select {
			case buffer.ch <- message:
				return true
			case <-ctx.Done():
				return false
			}
		}
	}
	return false
}

func (handler *ClientRoutine) closeBuffers() {
	handler.buffersMu.RLock()
	guards := make([]*visibilityGuard, 0)
	for _, buffer := range handler.buffers {
		buffer.sendMu.Lock()
		if !buffer.closed {
			buffer.closed = true
			close(buffer.ch)
			for message := range buffer.ch {
				guards = append(guards, message.Visibility)
			}
		}
		buffer.sendMu.Unlock()
	}
	handler.buffersMu.RUnlock()
	releaseVisibilityGuards(guards)
}

func releaseVisibilityGuards(guards []*visibilityGuard) {
	if len(guards) == 0 {
		return
	}
	workers := 10
	if len(guards) < workers {
		workers = len(guards)
	}
	jobs := make(chan *visibilityGuard)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for guard := range jobs {
				guard.Release()
			}
		}()
	}
	for _, guard := range guards {
		jobs <- guard
	}
	close(jobs)
	wg.Wait()
}

func (handler *ClientRoutine) CloseForTest() {
	handler.closeOnce.Do(handler.closeBuffers)
}

func (handler *ClientRoutine) buffersSnapshot() ([]*clientBuffer, <-chan struct{}) {
	handler.buffersMu.RLock()
	defer handler.buffersMu.RUnlock()
	buffers := make([]*clientBuffer, 0, len(handler.buffers))
	for _, buffer := range handler.buffers {
		buffers = append(buffers, buffer)
	}
	return buffers, handler.wake
}

func (handler *ClientRoutine) Receive(ctx context.Context) (MessageWrapper, bool) {
	for {
		buffers, wake := handler.buffersSnapshot()
		cases := make([]reflect.SelectCase, 0, len(buffers)+2)
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())})
		wakeIndex := -1
		if wake != nil {
			wakeIndex = len(cases)
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(wake)})
		}
		for _, buffer := range buffers {
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(buffer.ch)})
		}

		chosen, value, ok := reflect.Select(cases)
		if chosen == 0 {
			return MessageWrapper{}, false
		}
		if chosen == wakeIndex {
			continue
		}
		if ok {
			return value.Interface().(MessageWrapper), true
		}
		// A closed buffer is expected during shutdown. Rebuild the select set
		// so other buffers can still be drained if shutdown is extended.
	}
}

func startClientWorker(ctx context.Context, poolKey string, handler *ClientRoutine, sqsClient *sqs.SQS, wg *sync.WaitGroup) {
	var currentVisibility *visibilityGuard
	defer func() {
		if r := recover(); r != nil {
			currentVisibility.Release()
			utils.Error(fmt.Errorf("panic recovered in client worker [%s]: %v", poolKey, r))
		}
		wg.Done()
	}()

	for {
		msgWrapper, ok := handler.Receive(ctx)
		if !ok {
			utils.Warn(fmt.Sprintf("Shutting down worker for pool: %s", poolKey))
			return
		}
		currentVisibility = msgWrapper.Visibility
		// InventoryClient maps Source=apiengine wire clients onto api-engine-*
		// before stamp so admission targets the dedicated SMS write lane, not
		// marketing wecredit:sms / an unsupported trustfin:sms.
		admissionClient := channelHelper.InventoryClient(msgWrapper.Payload.Client, msgWrapper.Payload.Source)
		admissionChannel := msgWrapper.Payload.Channel
		if isCsvFallbackDispatch(msgWrapper.Payload) {
			if csvLane, ok := csvfallback.LaneFromPayload(msgWrapper.Payload.Client, msgWrapper.Payload.Channel); ok {
				admissionClient, admissionChannel = csvfallback.AsyncClient, csvLane.AsyncChannel
			}
		}
		if marketingAsyncActive(admissionClient, admissionChannel) {
			// High-water: brief WaitForCapacity, then Defer (not Release(0)) so a
			// saturated ZapCash lane cannot pin every shared worker and starve
			// healthy channels, and so SQS does not immediate-reclaim storm.
			if err := ensureAsyncAdmissionOrDefer(ctx, admissionClient, admissionChannel, msgWrapper.Visibility); err != nil {
				currentVisibility = nil
				if ctx.Err() != nil {
					return
				}
				continue
			}
		}
		startedAt := time.Now()
		isMessageProcessed, deleted := processMessage(ctx, sqsClient, msgWrapper.QueueURL, msgWrapper)
		msgWrapper.Visibility.Stop()
		currentVisibility = nil
		metrics.ValueByChannel(
			"ClientWorkerHoldMilliseconds",
			"Milliseconds",
			strings.ToLower(strings.TrimSpace(msgWrapper.Payload.Client)),
			strings.ToUpper(strings.TrimSpace(msgWrapper.Payload.Channel)),
			float64(time.Since(startedAt).Milliseconds()),
		)
		// processMessage owns SQS deletion. deleted=false is hold-ACK (async
		// enqueue fail, audit hold, unfinished PUSH, sealed repair) — visibility
		// timeout retries. Never delete here on (true, false); that ACKed audits away.
		if !deleted {
			utils.Debug(fmt.Sprintf("[Pool:%s] Message hold-ACK (processed=%v deleted=false); retry after visibility timeout", poolKey, isMessageProcessed))
		}
	}
}

func handleShutdown(cancelFunc context.CancelFunc) {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigChan
	utils.Warn(fmt.Sprintf("Received shutdown signal: %v", sig))
	cancelFunc()
}

func processMessage(ctx context.Context, sqsClient *sqs.SQS, queueURL string, msgWrapper MessageWrapper) (bool, bool) {
	msg := msgWrapper.Message
	data := msgWrapper.Payload

	if QueueLaneRejectsClient(queueURL, data.Client) {
		return refuseQueueClientMismatch(ctx, sqsClient, queueURL, msg, data)
	}
	if QueueLaneRejectsCsvFallbackPayload(queueURL, data) {
		return refuseQueueCsvFallbackSourceMismatch(ctx, sqsClient, queueURL, msg, data)
	}
	if QueueLaneRejectsTrustfinSMSPayload(queueURL, data.Source, data.Channel) {
		return refuseQueueTrustfinSMSPayloadMismatch(ctx, sqsClient, queueURL, msg, data)
	}
	if QueueLaneRejectsApiEnginePayload(queueURL, data.Source, data.Channel) {
		return refuseQueueApiEngineSourceMismatch(ctx, sqsClient, queueURL, msg, data)
	}

	// After lane accept: map Source=apiengine wire clients onto inventory Names so
	// AssignVendor / TemplateDetails / Clients match api-engine-* catalog rows.
	stampApiEngineInventoryClient(&data)
	msgWrapper.Payload = data

	// redis check : mobile_channel already exists. no api hit. upsert query.  redis key : mobile_channel -> sinch_responseid -> database insert.
	// continue
	// else store key in redis (mobile_channel)

	// Convert stage to string for Redis key
	// redisKey := channelHelper.GenerateRedisKey(data.Mobile, data.Channel, data.Stage)

	// // check if message already sent for once
	// exists, transactionId, errorMessage, err := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, redisKey, redis.RDB)
	// if err != nil {
	// 	utils.Error(fmt.Errorf("error in checking mobile: %s, redisKey: %s on redis: %v", data.Mobile, redisKey, err))
	// 	// Redis error is transient - don't delete message, let it retry
	// 	return false, false // message is not processed as redis check failed
	// }

	// // If we have data from Redis, handle accordingly
	// if exists {
	// 	// Priority: If we have a transactionId, the message was successfully processed before
	// 	if transactionId != "" {
	// 		// check if record already exists in output table
	// 		dataExistsAlready, err := CheckIfDataAlreadyExists(data, redisKey, transactionId)
	// 		if err != nil {
	// 			utils.Error(fmt.Errorf("error checking if data exists for mobile: %s, redisKey: %s, transactionId: %s: %v", data.Mobile, redisKey, transactionId, err))
	// 			return false, false
	// 		}

	// 		// for debugging purpose
	// 		if dataExistsAlready {
	// 			utils.Debug("Data already exists in output table, skipping processing")
	// 		} else {
	// 			utils.Debug("Data does not exist in output table, inserted new record")
	// 		}
	// 		deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	// 		if !deleted {
	// 			utils.Error(fmt.Errorf("failed to delete message after successful processing check: %v", err))
	// 		}
	// 		return true, deleted // message processed
	// 	}

	// 	// If we have an error message (and no transactionId), skip processing
	// 	if errorMessage != "" && transactionId == "" {
	// 		utils.Debug(fmt.Sprintf("Message already processed for redisKey: %s with error: %s, skipping", redisKey, errorMessage))
	// 		deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	// 		if !deleted {
	// 			utils.Error(fmt.Errorf("failed to delete message after error processing check: %v", err))
	// 		}
	// 		return true, deleted // message processed
	// 	}

	// 	// Redis key exists but no transactionId or errorMessage - new message
	// 	// Delete it to prevent reprocessing
	// 	// utils.Debug(fmt.Sprintf("Message already processed for redisKey: %s (key exists but no transactionId/errorMessage), deleting", redisKey))
	// 	// deleteMessage(ctx, sqsClient, queueURL, msg, data)
	// 	// return true // message processed
	// }

	// // If not exists, add key with blank value
	// err = redis.SetMobileChannelKey(redis.RDB, config.Configs.CommIdempotentKey, redisKey)
	// if err != nil {
	// 	utils.Error(fmt.Errorf("redis add failed: %v", err))
	// }

	if strings.EqualFold(data.Channel, variables.PUSH) {
		utils.Debug(fmt.Sprintf("PUSH payload received client=%s commId=%s eventId=%s deviceCount=%d",
			data.Client, data.CommId, data.EventId, len(data.DeviceTokens)))
	}

	data.Client = strings.ToLower(strings.TrimSpace(data.Client))
	data.Channel = strings.ToUpper(strings.TrimSpace(data.Channel))
	data.ProcessName = strings.ToUpper(strings.TrimSpace(data.ProcessName))
	data.AzureIdempotencyKey = fmt.Sprintf("%s_%s", strings.ToLower(data.ProcessName), strings.ToLower(data.Description))

	// Hold before Redis claim / vendor hit so Meta outages do not drain SQS.
	// Vendor-scoped hold is re-checked after AssignVendor inside channel handlers.
	if pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor); pause.PausePoll || pause.HoldQueue() {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold message client=%s channel=%s vendor=%s reason=%s",
			data.Client, data.Channel, data.Vendor, pause.Reason,
		))
		msgWrapper.Visibility.Defer(channelHelper.CommSendPauseHoldDeferSeconds)
		return false, false
	}

	dbMappedData, err := dbservices.MapIntoDbModel(data)
	if err != nil {
		utils.Error(fmt.Errorf("error in mapping data into dbModel: %v", err))
		// Data mapping error is likely permanent - delete message to prevent infinite retries
		// But log it for investigation
		deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete message after mapping error: %v", delErr))
		}
		return false, deleted // Return false to indicate processing failed
	}

	utils.Debug(fmt.Sprintf("[Client:%s CommId:%s] Processing %s", data.Client, data.CommId, data.Channel))

	// ZapCash single-hop: sdk.Send no longer claims Redis or writes *InputAuditTable.
	// That claim runs on AWS_ZAPCASH_QUEUE_URL. AWS_QUEUE_URL still goes through
	// sdk.Send for WhatsApp, RCS, SMS, and email. PUSH does not, so it claims here
	// on every consumer queue.
	if LenderEventClaimApplies(data, queueURL) {
		skipSend, redisTxn, redisErr, claimErr := claimOrSkipLenderSend(data)
		if claimErr != nil {
			utils.Error(fmt.Errorf("[Client:%s Channel:%s] zapcash redis claim failed: %v", data.Client, data.Channel, claimErr))
			return false, false
		}
		// A blank claim on the first receive is still in flight. A later receive
		// is past the 300s visibility timeout, and provider HTTP calls time out
		// at 30s, so that attempt has finished or died. Reclaim the blank field
		// and send. IVR writes ivr_attempted before the dial, so an in-flight
		// call is not blank. PUSH waits out EventClaimLease so a live FCM retry
		// is not stolen.
		redisKey := channelHelper.GenerateRedisKeyForRequest(data)
		if data.Channel == variables.PUSH && marketingRedisClaimBlank(redisTxn, redisErr) && approximateReceiveCount(msg) > 1 {
			reclaimed, relErr := redis.ReclaimExpiredPushClaim(redis.RDB, config.Configs.CommIdempotentKey, redisKey, time.Now().Add(-push.EventClaimLease))
			if relErr != nil {
				utils.Error(fmt.Errorf("[Client:%s Channel:%s] push event claim reclaim failed: %v", data.Client, data.Channel, relErr))
				return false, false
			}
			if !reclaimed {
				reclaimed, relErr = redis.ReclaimUnstampedPushClaim(redis.RDB, config.Configs.CommIdempotentKey, redisKey)
				if relErr != nil {
					utils.Error(fmt.Errorf("[Client:%s Channel:%s] push event claim reclaim failed: %v", data.Client, data.Channel, relErr))
					return false, false
				}
			}
			if reclaimed {
				skipSend, redisTxn, redisErr, claimErr = claimOrSkipLenderSend(data)
				if claimErr != nil {
					utils.Error(fmt.Errorf("[Client:%s Channel:%s] zapcash redis claim failed after reclaim: %v", data.Client, data.Channel, claimErr))
					return false, false
				}
			}
		} else if ShouldReclaimBlankZapCashClaim(data.Channel, redisTxn, redisErr, approximateReceiveCount(msg)) {
			if _, relErr := redis.ReclaimBlankMobileChannelKey(redis.RDB, config.Configs.CommIdempotentKey, redisKey); relErr != nil {
				utils.Error(fmt.Errorf("[Client:%s Channel:%s] zapcash blank redis reclaim failed: %v", data.Client, data.Channel, relErr))
				return false, false
			}
			skipSend, redisTxn, redisErr, claimErr = claimOrSkipLenderSend(data)
			if claimErr != nil {
				utils.Error(fmt.Errorf("[Client:%s Channel:%s] zapcash redis claim failed after reclaim: %v", data.Client, data.Channel, claimErr))
				return false, false
			}
		}
		if skipSend {
			if PushRedeliveryWaits(data.Channel, redisTxn, redisErr) {
				return false, false
			}
			if isCsvFallbackDispatch(data) {
				return replayCsvFallbackTerminal(ctx, data, sqsClient, queueURL, msg, redisTxn, redisErr, msgWrapper.RedriveMaxReceiveCount)
			}
			// Sealed accept with missing Core audits: durable enqueue or sync repair
			// before ACK. Blank in-flight duplicates still delete immediately.
			if !marketingRedisClaimBlank(redisTxn, redisErr) {
				if !repairZapCashSealedChannelAudits(ctx, data, dbMappedData, redisTxn, redisErr) {
					if !ShouldForceAckSealedZapCash(msg, msgWrapper.RedriveMaxReceiveCount) {
						return true, false
					}
					logForceAckSealedZapCashNearDLQ(msg, data, "sealed_repair", msgWrapper.RedriveMaxReceiveCount)
				}
			}
			deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete duplicate in-flight zapcash message: %v", delErr))
			}
			return true, deleted
		}

		data.CommId = sdkServices.ResolveCommID(data.CommId, data.Client)
		dbMappedData["CommId"] = data.CommId
		if data.Channel == variables.Email {
			delete(dbMappedData, "Mobile")
			dbMappedData["Email"] = data.Email
		}
		// sdk.Send used to write SMS and email input audits. WhatsApp and RCS
		// handlers still write those input rows, so this block must not insert them.
		if table := ZapCashDirectInputAuditTable(data.Channel); table != "" {
			database.InsertRow(data.Client, table, dbMappedData)
		}

		if data.Channel == variables.PUSH {
			claimID, stampErr := redis.AdoptBlankPushClaim(redis.RDB, config.Configs.CommIdempotentKey, redisKey)

			if stampErr != nil {
				utils.Error(fmt.Errorf("[Client:%s Channel:%s] push event claim stamp failed: %v", data.Client, data.Channel, stampErr))
				if !strings.Contains(stampErr.Error(), "not blank") {
					_, _ = redis.ReclaimBlankMobileChannelKey(redis.RDB, config.Configs.CommIdempotentKey, redisKey)
				}
				return false, false
			}

			ctx = push.WithEventClaim(ctx, claimID)
		}
	}

	switch data.Channel {
	case variables.WhatsApp:
		isMessageProcessed, deleted := handleWhatsapp(ctx, data, dbMappedData, sqsClient, queueURL, msg, msgWrapper.RedriveMaxReceiveCount)
		return isMessageProcessed, deleted
	case variables.RCS:
		isMessageProcessed, deleted := handleRCS(ctx, data, dbMappedData, sqsClient, queueURL, msg, msgWrapper.RedriveMaxReceiveCount)
		return isMessageProcessed, deleted
	case variables.SMS:
		isMessageProcessed, deleted := handleSMS(ctx, data, dbMappedData, sqsClient, queueURL, msg, msgWrapper.RedriveMaxReceiveCount)
		return isMessageProcessed, deleted
	case variables.Email:
		isMessageProcessed, deleted := handleEmail(ctx, data, dbMappedData, sqsClient, queueURL, msg)
		return isMessageProcessed, deleted
	case variables.PUSH:
		isMessageProcessed, deleted := handlePush(ctx, data, sqsClient, queueURL, msg, msgWrapper.RedriveMaxReceiveCount)
		return isMessageProcessed, deleted
	case variables.IVR:
		return handleIVR(ctx, data, dbMappedData, sqsClient, queueURL, msg, msgWrapper.RedriveMaxReceiveCount)
	default:
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] invalid channel: %s", data.Client, data.CommId, data.Channel))
		// Delete invalid messages to prevent unnecessary retries
		deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete message with invalid channel: %v", err))
		}
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return true, deleted // message processed (rejected due to invalid channel)
	}
}

func handleIVR(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	if isCsvFallbackDispatch(data) {
		return handleCsvFallbackIVR(ctx, data, dbMappedData, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if !AssignVendor(&data) {
		return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
	}

	if pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor); pause.HoldQueue() || pause.PausePoll {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold IVR after vendor assign client=%s vendor=%s reason=%s",
			data.Client, data.Vendor, pause.Reason,
		))
		return false, false
	}

	result := ivr.SendAttempt(ctx, &data, dbMappedData)
	if result.InactiveVendor {
		return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
	}

	if result.AlreadyMarked {
		// Same repair as skipSend: derive IsSent from the sealed claim so
		// rejected redeliveries are not recorded as accepts, and sync hold-ACK
		// redeliveries retry both audits before delete.
		redisKey := channelHelper.GenerateRedisKeyForRequest(data)
		_, redisTxn, redisErr, getErr := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, redisKey, redis.RDB)
		if getErr != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s] IVR redelivery claim read failed: %v", data.Client, data.CommId, getErr))
			return true, false
		}

		if !repairZapCashSealedChannelAudits(ctx, data, dbMappedData, redisTxn, redisErr) {
			if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
				return true, false
			}
			logForceAckSealedZapCashNearDLQ(msg, data, "ivr_sealed_repair", redriveMaxReceiveCount)
		}

		deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete already-marked IVR message: %v", delErr))
		}
		return true, deleted
	}

	if result.DeferredPersist {
		if err := enqueueZapCashCoreAudits(ctx, data, result.InputAudit, result.OutputAudit); err != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s] IVR async audit enqueue failed: %v", data.Client, data.CommId, err))
			// Cutoff / not-sent / provider-reject set DeleteMessage so a full
			// zapcash:ivr write stream cannot hold the SQS receipt overnight.
			if !result.DeleteMessage && !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
				return true, false
			}
			if !result.DeleteMessage {
				logForceAckSealedZapCashNearDLQ(msg, data, "ivr_enqueue_fail", redriveMaxReceiveCount)
			}
		}
		deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete message after IVR async audit enqueue: %v", delErr))
		}
		return true, deleted
	}

	if !result.DeleteMessage {
		return false, false
	}

	deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if !deleted {
		utils.Error(fmt.Errorf("failed to delete message after IVR attempt: %v", delErr))
	}

	return true, deleted
}

func handlePush(ctx context.Context, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	if isCsvFallbackDispatch(data) {
		return handleCsvFallbackPush(ctx, data, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if !AssignVendor(&data) {
		return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
	}

	if pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor); pause.HoldQueue() || pause.PausePoll {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold PUSH after vendor assign client=%s vendor=%s reason=%s",
			data.Client, data.Vendor, pause.Reason,
		))
		return false, false
	}

	asyncCore := zapCashCoreAsyncActive(data.Client, data.Channel)
	result, err := push.Send(ctx, data)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] PUSH processing failed: %w",
			data.Client, data.CommId, data.EventId, err))
	}

	// A redelivery owns the claim. Persist audits first, then note terminals so a
	// busy/failed insert can still retry FreshOutputAudits on the next receive.
	if result.Superseded {
		if writeErr := writePushAuditsDurable(data, result); writeErr != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] PUSH superseded audit write failed: %w",
				data.Client, data.CommId, data.EventId, writeErr))
			return false, false
		}

		_ = notePushFreshTerminals(data, result.FreshOutputAudits)
		return false, false
	}

	// Unfinished token batches stay on the queue. Durable sync write then note so
	// retries never mark tokens whose audits were dropped as busy/failed.
	if !PushAttemptDeletesSQS(result) {
		if writeErr := writePushAuditsDurable(data, result); writeErr != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] PUSH unfinished audit write failed: %w",
				data.Client, data.CommId, data.EventId, writeErr))
			// Keep the blank claim so redelivery retries FreshOutputAudits without
			// re-hitting FCM for tokens already accepted on this attempt.
			return result.Processed, false
		}

		_ = notePushFreshTerminals(data, result.FreshOutputAudits)
		releaseOwnedEventClaim(ctx, data, queueURL)
		return result.Processed, false
	}

	if txn, errMsg := ZapCashPushClaimSeal(result); txn != "" || errMsg != "" {
		if sealErr := sealZapCashPushClaim(data, queueURL, txn, errMsg); sealErr != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] PUSH claim seal failed: %w",
				data.Client, data.CommId, data.EventId, sealErr))
		}
	}

	if asyncCore {
		// Note before enqueue so sealed redelivery can rebuild every token even
		// when the stream is paused. Hold ACK if notes fail — partial notes would
		// drop unaudited tokens from RebuildTerminalOutputAudits.
		if noteErr := notePushFreshTerminals(data, result.FreshOutputAudits); noteErr != nil {
			if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
				return result.Processed, false
			}
			logForceAckSealedZapCashNearDLQ(msg, data, "push_note_fail", redriveMaxReceiveCount)
		} else if enqueueErr := enqueueZapCashPushAudits(ctx, data, result); enqueueErr != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] PUSH async audit enqueue failed: %v",
				data.Client, data.CommId, data.EventId, enqueueErr))
			if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
				return result.Processed, false
			}
			logForceAckSealedZapCashNearDLQ(msg, data, "push_enqueue_fail", redriveMaxReceiveCount)
		}

		deleted, deleteErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if deleteErr != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] failed to delete terminal PUSH message: %w",
				data.Client, data.CommId, data.EventId, deleteErr))
		}

		return result.Processed, deleted
	}

	if writeErr := writePushAuditsDurable(data, result); writeErr != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] PUSH terminal audit write failed: %w",
			data.Client, data.CommId, data.EventId, writeErr))
		if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
			return result.Processed, false
		}
		logForceAckSealedZapCashNearDLQ(msg, data, "push_sync_audit_fail", redriveMaxReceiveCount)
	}

	_ = notePushFreshTerminals(data, result.FreshOutputAudits)
	deleted, deleteErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if deleteErr != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] failed to delete terminal PUSH message: %w",
			data.Client, data.CommId, data.EventId, deleteErr))
	}
	return result.Processed, deleted
}

func notePushFreshTerminals(data sdkModels.CommApiRequestBody, outputs []map[string]interface{}) error {
	if noteErr := push.NoteFreshTerminals(data, outputs); noteErr != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] PUSH terminal note failed: %w",
			data.Client, data.CommId, data.EventId, noteErr))
		return noteErr
	}
	return nil
}

// ZapCashPushClaimSeal is the outer EventId outcome for a finished PUSH attempt.
// A provider message id is stored as the transaction id. Any other terminal
// result stores an error so the claim is no longer blank. An unfinished attempt
// returns empty values and must not be sealed.
func ZapCashPushClaimSeal(result push.Result) (transactionID, errorMessage string) {
	if !result.AckSQS {
		return "", ""
	}
	for _, output := range result.OutputAudits {
		messageID, _ := output["ProviderMessageId"].(string)
		if messageID = strings.TrimSpace(messageID); messageID != "" {
			return messageID, ""
		}
	}
	if result.Submitted > 0 {
		return "push-submitted", ""
	}
	return "", "push terminal"
}

func sealZapCashPushClaim(data sdkModels.CommApiRequestBody, queueURL, transactionID, errorMessage string) error {
	if !LenderEventClaimApplies(data, queueURL) {
		return nil
	}
	if transactionID != "" {
		return channelHelper.UpdateRedisTransactionId(data, transactionID)
	}
	return channelHelper.UpdateRedisErrorMessage(data, errorMessage)
}

// writePushAuditsDurable records PUSH input/output with InsertRowSync so a busy
// or failed write is visible to the caller. Callers must note terminals only
// after this returns nil, otherwise retries replay noted tokens and skip audits.
// Input is marked in Redis after a successful insert so a later async Core record
// skips re-inserting it when some tokens were already sync-written.
func writePushAuditsDurable(data sdkModels.CommApiRequestBody, result push.Result) error {
	if result.InputAudit != nil && result.Replayed == 0 && len(result.FreshOutputAudits) > 0 {
		if err := database.InsertRowSync(data.Client, config.Configs.PushInputAuditTable, result.InputAudit); err != nil {
			return err
		}
		if err := channelHelper.MarkChannelAuditSideWritten(data, redis.AuditSideInput); err != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] PUSH input audit written but Redis mark failed: %w",
				data.Client, data.CommId, data.EventId, err))
		}
	}

	for _, output := range result.FreshOutputAudits {
		if err := database.InsertRowSync(data.Client, config.Configs.PushOutputTable, output); err != nil {
			return err
		}
	}

	return nil
}

// PushAttemptDeletesSQS is true when this PUSH attempt is finished.
// WhatsApp and RCS delete on that same condition. An unfinished token batch
// stays on the queue. A superseded delivery belongs to the claim owner.
func PushAttemptDeletesSQS(result push.Result) bool {
	return result.AckSQS && !result.Superseded
}

func handleWhatsapp(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	if isCsvFallbackDispatch(data) {
		return handleCsvFallbackWhatsapp(ctx, data, dbMappedData, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if isMarketingWPDispatch(data) {
		return handleMarketingWhatsapp(ctx, data, dbMappedData, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}

	maxCountInt, _ := strconv.Atoi(config.Configs.CreditSeaWhatsappMaxCount)
	if data.Client == variables.CreditSea {
		count, err := redis.GetCreditSeaCounter(context.Background(), redis.RDB, redis.CreditSeaWhatsappCount)
		if err != nil {
			utils.Error(fmt.Errorf("redis error: %v", err))
		}
		if strings.TrimSpace(data.Vendor) == "" {
			data.Vendor = variables.SINCH
		} else if !AssignVendor(&data) {
			return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
		}
		if count > maxCountInt {
			utils.Error(fmt.Errorf("CreditSea Whatsapp count exceeded: current count:%d, maxCount:%d", count, maxCountInt))
			dbMappedData["CommId"] = data.CommId
			database.InsertRow(data.Client, config.Configs.SdkWhatsappInputTable, dbMappedData)
			database.InsertRow(data.Client, config.Configs.WhatsappOutputTable, map[string]interface{}{
				"CommId":          data.CommId,
				"Vendor":          data.Vendor,
				"MobileNumber":    data.Mobile,
				"IsSent":          false,
				"ResponseMessage": fmt.Sprintf("CreditSea whatsapp limit exceeded. Message not sent for commid: %s", data.CommId),
			})
			deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after CreditSea limit exceeded: %v", err))
			}
			releaseZapCashClaimIfUnsent(data, queueURL, false)
			return true, deleted // message processed but not sent as CreditSea whatsapp limit exceeded
		}
	} else {
		if !AssignVendor(&data) {
			return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
		}
	}

	if pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor); pause.HoldQueue() || pause.PausePoll {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold WhatsApp after vendor assign client=%s vendor=%s reason=%s",
			data.Client, data.Vendor, pause.Reason,
		))
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return false, false
	}

	// Non-marketing WhatsApp also requires the channel input audit. RawCommData
	// is a separate legacy source table and must not control this audit write.
	dbMappedData["CommId"] = data.CommId
	asyncCore := zapCashCoreAsyncActive(data.Client, data.Channel)
	zapCashClient := strings.EqualFold(strings.TrimSpace(data.Client), variables.ZapCash)
	inputAudit := copyAuditMap(dbMappedData)
	var inputErr error
	switch {
	case asyncCore:
	case zapCashClient:
		inputErr = channelHelper.PersistZapCashAuditIfNeeded(data, config.Configs.SdkWhatsappInputTable, redis.AuditSideInput, dbMappedData)
	default:
		database.InsertRow(data.Client, config.Configs.SdkWhatsappInputTable, dbMappedData)
	}
	var deleted bool
	var delErr error

	wpResult, err := whatsapp.SendWpByProcess(data)
	if wpResult.Held {
		utils.Warn(fmt.Sprintf("COMM_SEND_PAUSE held WhatsApp send client=%s commId=%s vendor=%s", data.Client, data.CommId, data.Vendor))
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return false, false
	}
	isMessageProcessed := wpResult.Processed
	dbMappedData = wpResult.DBData
	if err != nil {
		utils.Error(fmt.Errorf("error in sending whatsapp: %v", err))
		outputRow := MapWhatsappMysqlOutput(dbMappedData)
		if asyncCore && isMessageProcessed {
			if enqueueErr := enqueueZapCashCoreAudits(ctx, data, inputAudit, outputRow); enqueueErr != nil {
				utils.Error(fmt.Errorf("[Client:%s CommId:%s] WhatsApp async audit enqueue failed: %v", data.Client, data.CommId, enqueueErr))
				if !(wpResult.Accepted && ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount)) {
					releaseZapCashClaimIfUnsent(data, queueURL, wpResult.Accepted)
					return isMessageProcessed, false
				}
				logForceAckSealedZapCashNearDLQ(msg, data, "whatsapp_enqueue_fail", redriveMaxReceiveCount)
			}

			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after partial whatsapp processing: %v", delErr))
			}

			releaseZapCashClaimIfUnsent(data, queueURL, wpResult.Accepted)
			return isMessageProcessed, deleted
		}

		outputErr := persistWhatsappOutputAudit(data, outputRow, zapCashClient)
		if isMessageProcessed {
			if zapCashClient && database.HoldSQSAckAfterAcceptedAudits(wpResult.Accepted, inputErr, outputErr) {
				if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
					logHeldSQSAckForAudits(data, "WhatsApp", inputErr, outputErr)
					releaseZapCashClaimIfUnsent(data, queueURL, wpResult.Accepted)
					return isMessageProcessed, false
				}
				logForceAckSealedZapCashNearDLQ(msg, data, "whatsapp_audit_hold", redriveMaxReceiveCount)
			}

			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after partial whatsapp processing: %v", delErr))
			}
		} else if isMarketingSMSDispatch(data) {
			releaseMarketingDispatchClaims(data)
		}
		releaseZapCashClaimIfUnsent(data, queueURL, wpResult.Accepted)
		return isMessageProcessed, deleted
	}

	if ShouldSubmitZapCashMonitoring(data, wpResult.Accepted) {
		if !monitoring.TrySubmit(monitoring.AcceptedResult{
			Payload:           data,
			ResolvedVendor:    wpResult.ResolvedVendor,
			ResolvedTemplate:  wpResult.ResolvedTemplate,
			TemplateVariables: wpResult.TemplateVariables,
			TransactionID:     wpResult.TransactionID,
		}) {
			utils.Warn(fmt.Sprintf("[Client:%s CommId:%s] ZapCash monitoring copy dropped after accepted WhatsApp send for vendor=%s template=%s",
				data.Client, data.CommId, wpResult.ResolvedVendor, wpResult.ResolvedTemplate))
		}
	}

	outputRow := MapWhatsappMysqlOutput(dbMappedData)
	if asyncCore {
		if isMessageProcessed {
			if err := enqueueZapCashCoreAudits(ctx, data, inputAudit, outputRow); err != nil {
				utils.Error(fmt.Errorf("[Client:%s CommId:%s] WhatsApp async audit enqueue failed: %v", data.Client, data.CommId, err))
				if !(wpResult.Accepted && ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount)) {
					releaseZapCashClaimIfUnsent(data, queueURL, wpResult.Accepted)
					return isMessageProcessed, false
				}
				logForceAckSealedZapCashNearDLQ(msg, data, "whatsapp_enqueue_fail", redriveMaxReceiveCount)
			}

			deleted, err = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after successful whatsapp processing: %v", err))
			}
		} else if isMarketingSMSDispatch(data) {
			releaseMarketingDispatchClaims(data)
		}

		releaseZapCashClaimIfUnsent(data, queueURL, wpResult.Accepted)
		return isMessageProcessed, deleted
	}

	outputErr := persistWhatsappOutputAudit(data, outputRow, zapCashClient)
	if isMessageProcessed {
		if zapCashClient && database.HoldSQSAckAfterAcceptedAudits(wpResult.Accepted, inputErr, outputErr) {
			if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
				logHeldSQSAckForAudits(data, "WhatsApp", inputErr, outputErr)
				releaseZapCashClaimIfUnsent(data, queueURL, wpResult.Accepted)
				return isMessageProcessed, false
			}
			logForceAckSealedZapCashNearDLQ(msg, data, "whatsapp_audit_hold", redriveMaxReceiveCount)
		}

		deleted, err = deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete message after successful whatsapp processing: %v", err))
		}
	} else if isMarketingSMSDispatch(data) {
		releaseMarketingDispatchClaims(data)
	}

	releaseZapCashClaimIfUnsent(data, queueURL, wpResult.Accepted)
	return isMessageProcessed, deleted

}

// MarketingWhatsappDependencies defines the dependencies for marketing WhatsApp dispatch.
// Terminal outcomes write Marketing CommWhatsappMarketingOutput, which gates ACK.
// MySQL WhatsappOutputTable is a log-only audit insert.
type MarketingWhatsappDependencies struct {
	Claim       func(sdkModels.CommApiRequestBody) (bool, bool, string, string, error)
	Assign      func(*sdkModels.CommApiRequestBody) bool
	Send        func(sdkModels.CommApiRequestBody) (bool, map[string]interface{}, error)
	UpdateError func(sdkModels.CommApiRequestBody, string) error
	// WriteInputAudit persists SdkWhatsappInputTable (best-effort; SMS SdkSmsInput parity).
	WriteInputAudit func(sdkModels.CommApiRequestBody, map[string]interface{}) error
	// WriteOutput persists using the current request payload (post-Assign / ResolveCommID).
	WriteOutput func(sdkModels.CommApiRequestBody, map[string]interface{}) error
	// OutputRecorded checks Marketing output for SourceRowId (Redis skip-send redelivery idempotency).
	OutputRecorded func(int64) (bool, error)
	Delete         func(sdkModels.CommApiRequestBody) (bool, error)
	Release        func(sdkModels.CommApiRequestBody)
	Blank          func(sdkModels.CommApiRequestBody, *sqs.Message, int)
}

// isCsvFallbackDispatch is true for Source=csvfallback with a CSV line SourceRowId.
func isCsvFallbackDispatch(data sdkModels.CommApiRequestBody) bool {
	return strings.EqualFold(strings.TrimSpace(data.Source), "csvfallback") && data.SourceRowId != 0
}

func isCsvFallbackSMSDispatch(data sdkModels.CommApiRequestBody) bool {
	return isCsvFallbackDispatch(data) && strings.EqualFold(strings.TrimSpace(data.Channel), variables.SMS)
}

func csvFallbackAsyncActive(lane csvfallback.Lane) bool {
	return persistence.AsyncEnabled(csvfallback.AsyncClient, lane.AsyncChannel) &&
		persistence.WriterActive(csvfallback.AsyncClient, lane.AsyncChannel)
}

func enqueueCsvFallbackAudit(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody, output map[string]interface{}, terminal *redisModels.MobileChannelRedisData) error {
	unsealed := terminal != nil
	if terminal == nil {
		stored, err := channelHelper.GetRedisTerminalResult(data)
		if err != nil {
			return err
		}
		if strings.TrimSpace(stored.HitAt) == "" {
			if err := channelHelper.SealRedisTerminalResult(data, stored.TransactionId, stored.ProviderMessageID, stored.Outcome, stored.ErrorMessage, time.Now()); err != nil {
				return err
			}
			stored, err = channelHelper.GetRedisTerminalResult(data)
			if err != nil {
				return err
			}
		}
		terminal = &stored
	}
	record, err := persistence.CsvFallbackRecord(csvfallback.AsyncClient, lane.AsyncChannel, lane.AuditTable(), data, output, *terminal)
	if err != nil {
		return err
	}
	if unsealed {
		_, err = persistence.EnqueueCsvFallbackWithoutSeal(ctx, record)
		return err
	}
	_, err = persistence.EnqueueDurably(ctx, record)
	return err
}

func writeCsvFallbackOutput(ctx context.Context, lane csvfallback.Lane, payload sdkModels.CommApiRequestBody, output map[string]interface{}, terminal *redisModels.MobileChannelRedisData) error {
	if csvFallbackAsyncActive(lane) {
		return enqueueCsvFallbackAudit(ctx, lane, payload, output, terminal)
	}
	if database.DBtechWrite == nil {
		return fmt.Errorf("communication MySQL unavailable for csvfallback audit")
	}
	return database.InsertCsvFallbackAudit(database.DBtechWrite, lane.AuditTable(), payload, output)
}

func csvFallbackOutputRecorded(lane csvfallback.Lane, data sdkModels.CommApiRequestBody) (bool, error) {
	if csvFallbackAsyncActive(lane) {
		// A sealed redelivery may follow a failed enqueue; enqueue again. The
		// writer treats a duplicate EventId as success.
		return false, nil
	}
	if database.DBtechWrite == nil {
		return false, fmt.Errorf("communication MySQL unavailable")
	}
	return database.CsvFallbackAuditExists(database.DBtechWrite, lane.AuditTable(), data.EventId)
}

// handleCsvFallbackWhatsapp sends WA from a CSV Marketing-bypass lane.
// ACK is gated on Tech CSV audit (async stream when enabled) — no Marketing DB.
func handleCsvFallbackWhatsapp(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	lane, ok := csvfallback.LaneFromPayload(data.Client, data.Channel)
	if !ok {
		if qLane, qOK := csvfallback.LaneFromQueueURL(queueURL); qOK {
			lane = qLane
			ok = true
		}
	}
	if !ok || !lane.IsWhatsApp() {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback whatsapp lane unresolved", data.Client, data.EventId))
		return false, false
	}
	if !csvFallbackAsyncActive(lane) && database.DBtechWrite == nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback refused: communication MySQL unavailable", data.Client, data.EventId))
		return false, false
	}

	deps := MarketingWhatsappDependencies{
		Claim:  claimCsvFallbackWhatsapp,
		Assign: AssignVendor,
		Send: func(msg sdkModels.CommApiRequestBody) (bool, map[string]interface{}, error) {
			result, err := whatsapp.SendWpByProcess(msg)
			return result.Processed, result.DBData, err
		},
		UpdateError:     channelHelper.UpdateRedisErrorMessage,
		WriteInputAudit: nil, // deliberately skip SdkWhatsappInputTable
		WriteOutput: func(payload sdkModels.CommApiRequestBody, output map[string]interface{}) error {
			err := writeCsvFallbackOutput(ctx, lane, payload, output, nil)
			if err != nil && csvFallbackForceAck(lane, payload, msg, redriveMaxReceiveCount, "audit_fail") {
				utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback %s audit failed: %v", payload.Client, payload.EventId, lane.ID, err))
				return nil
			}
			return err
		},
		OutputRecorded: func(_ int64) (bool, error) {
			return csvFallbackOutputRecorded(lane, data)
		},
		Delete: func(payload sdkModels.CommApiRequestBody) (bool, error) {
			return deleteMessage(ctx, sqsClient, queueURL, msg, payload)
		},
		Release: releaseMarketingDispatchClaims,
		Blank:   recordBlankMarketingWhatsappClaim,
	}

	return HandleMarketingWhatsappWithDependencies(data, dbMappedData, msg, redriveMaxReceiveCount, deps)
}

// handleCsvFallbackSMS sends promotional SMS from a CSV Marketing-bypass lane.
func handleCsvFallbackSMS(ctx context.Context, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	lane, ok := resolveCsvFallbackLane(data, queueURL, variables.SMS)
	if !ok {
		return false, false
	}

	skipSend, campaignDuplicate, redisTxn, redisErr, claimErr := claimCsvFallbackSend(data, msg)
	if claimErr != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback SMS redis claim failed: %v", data.Client, data.EventId, claimErr))
		return false, false
	}
	if skipSend {
		if redisErr == csvFallbackAttempted {
			return replayStampedCsvFallback(ctx, lane, data, sqsClient, queueURL, msg)
		}
		if csvFallbackClaimInFlight(redisTxn, redisErr) {
			return false, false
		}
		replay := sms.TerminalReplayResult(data, redisTxn, redisErr)
		return finishCsvFallback(ctx, lane, data, replay.DBData, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if campaignDuplicate {
		return rejectCsvFallback(ctx, lane, data, campaignDuplicateError(data), sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}

	if lane.ID == csvfallback.LaneTrustfinSMS && !AssignVendor(&data) {
		return rejectCsvFallback(ctx, lane, data, csvFallbackInactiveVendor, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}

	attempted := false
	result, err := sms.SendSmsWithAttemptGuard(ctx, data, func() error {
		attempted = true
		return stampCsvFallbackAttempt(data)
	})
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback SMS send error: %v", data.Client, data.EventId, err))
	}
	if !result.AckSQS {
		switch {
		case !attempted:
			releaseMarketingDispatchClaims(data)
		case result.Outcome == smsoutcome.FailedRetryable:
			releaseRetryableCsvFallbackAttempt(data)
		}
		return false, false
	}

	if err != nil || !attempted {
		// Some validation and compliance outcomes return before the provider guard.
		reason := complianceFailureMessage(result)
		if result.Accepted {
			reason = ""
		}
		if sealErr := channelHelper.SealRedisTerminalResult(data, result.TransactionID, result.TransactionID, result.Outcome, reason, time.Now()); sealErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback SMS terminal seal failed: %v", data.Client, data.EventId, sealErr))
			if attempted {
				return finishCsvFallbackWithoutSeal(ctx, lane, data, result.DBData, sqsClient, queueURL, msg)
			}
			return false, false
		}
	}
	return finishCsvFallback(ctx, lane, data, result.DBData, sqsClient, queueURL, msg, redriveMaxReceiveCount)
}

// handleMarketingWhatsapp handles marketing WhatsApp dispatch.
func handleMarketingWhatsapp(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	deps := MarketingWhatsappDependencies{
		Claim:  claimOrSkipMarketingDispatch,
		Assign: AssignVendor,
		Send: func(msg sdkModels.CommApiRequestBody) (bool, map[string]interface{}, error) {
			result, err := whatsapp.SendWpByProcess(msg)
			return result.Processed, result.DBData, err
		},
		UpdateError: channelHelper.UpdateRedisErrorMessage,
		WriteInputAudit: func(payload sdkModels.CommApiRequestBody, audit map[string]interface{}) error {
			database.InsertRow(payload.Client, config.Configs.SdkWhatsappInputTable, audit)
			return nil
		},
		WriteOutput: func(payload sdkModels.CommApiRequestBody, output map[string]interface{}) error {
			if marketingAsyncActive(payload.Client, payload.Channel) {
				persistErr := enqueueMarketingWhatsapp(ctx, payload, output)
				if persistErr != nil {
					return persistErr
				}

				// The MySQL audit remains best-effort/off-caller. Only the Marketing
				// output gate moves to the durable stream.
				database.InsertRow(
					payload.Client,
					config.Configs.WhatsappOutputTable,
					MapMarketingWhatsappMysqlOutput(payload, output),
				)
				return nil
			}

			// Marketing SQL Server output still gates ACK. The MySQL audit insert is log-only.
			_, marketingErr := RunParallelSMSPostSendWrites(
				func() error {
					database.InsertRow(
						payload.Client,
						config.Configs.WhatsappOutputTable,
						MapMarketingWhatsappMysqlOutput(payload, output),
					)
					return nil
				},
				func() error {
					marketingDB := database.MarketingDBForClient(payload.Client)
					if marketingDB == nil {
						return fmt.Errorf("marketing database unavailable for client %s", payload.Client)
					}
					return database.InsertData(
						config.WhatsappMarketingOutputTableForClient(payload.Client),
						marketingDB,
						MapMarketingWhatsappOutput(payload, output),
					)
				},
			)
			if marketingErr != nil {
				logWhatsappPostSendPersistenceFailure(payload, nil, marketingErr)
				return marketingErr
			}
			return nil
		},
		OutputRecorded: func(sourceRowId int64) (bool, error) {
			marketingDB := database.MarketingDBForClient(data.Client)
			if marketingDB == nil {
				return false, fmt.Errorf("marketing database unavailable for client %s", data.Client)
			}
			return database.CommWhatsappMarketingOutputExists(
				marketingDB,
				config.WhatsappMarketingOutputTableForClient(data.Client),
				sourceRowId,
			)
		},
		Delete: func(payload sdkModels.CommApiRequestBody) (bool, error) {
			return deleteMessage(ctx, sqsClient, queueURL, msg, payload)
		},
		Release: releaseMarketingDispatchClaims,
		Blank:   recordBlankMarketingWhatsappClaim,
	}

	return HandleMarketingWhatsappWithDependencies(data, dbMappedData, msg, redriveMaxReceiveCount, deps)
}

// writeMarketingWhatsappTerminalOutput persists a terminal WA outcome to both audit sinks, then ACKs SQS.
func writeMarketingWhatsappTerminalOutput(data sdkModels.CommApiRequestBody, deps MarketingWhatsappDependencies, output map[string]interface{}, deleteFailMsg string) (bool, bool) {
	if err := deps.WriteOutput(data, output); err != nil {
		return false, false
	}

	deleted, err := deps.Delete(data)
	if !deleted {
		utils.Error(fmt.Errorf("%s: %v", deleteFailMsg, err))
	}

	return true, deleted
}

// HandleMarketingWhatsappWithDependencies handles marketing WhatsApp dispatch with dependencies.
func HandleMarketingWhatsappWithDependencies(data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, msg *sqs.Message, redriveMaxReceiveCount int, deps MarketingWhatsappDependencies) (bool, bool) {
	skipSend, campaignDuplicate, redisTxn, redisErr, claimErr := deps.Claim(data)
	if claimErr != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] marketing WhatsApp redis claim failed: %v", data.Client, data.EventId, claimErr))
		return false, false
	}

	// A blank claim on the first receive means another worker still holds it.
	// A redelivery means that visibility window expired. Drop the orphan blank
	// field and claim again so the vendor send can proceed.
	if skipSend && marketingRedisClaimBlank(redisTxn, redisErr) && approximateReceiveCount(msg) > 1 && deps.Release != nil {
		deps.Release(data)
		skipSend, campaignDuplicate, redisTxn, redisErr, claimErr = deps.Claim(data)
		if claimErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] marketing WhatsApp redis reclaim failed: %v", data.Client, data.EventId, claimErr))
			return false, false
		}
	}

	if skipSend {
		if marketingRedisClaimBlank(redisTxn, redisErr) {
			deps.Blank(data, msg, redriveMaxReceiveCount)
			return false, false
		}

		// Redelivery after a successful terminal write: repair SQS only (SMS tracking idempotency parity).
		if data.SourceRowId != 0 && deps.OutputRecorded != nil {
			alreadyRecorded, existsErr := deps.OutputRecorded(data.SourceRowId)
			if existsErr != nil {
				utils.Error(fmt.Errorf("[Client:%s SourceRowId:%d] marketing WhatsApp output existence check failed: %v", data.Client, data.SourceRowId, existsErr))
				return false, false
			}

			if alreadyRecorded {
				deleted, delErr := deps.Delete(data)
				if !deleted {
					utils.Error(fmt.Errorf("failed to delete redelivered marketing WhatsApp after output already recorded: %v", delErr))
				}
				return true, deleted
			}
		}

		output := map[string]interface{}{}
		if txn := strings.TrimSpace(redisTxn); txn != "" {
			output["IsSent"] = true
			output["TransactionId"] = txn
		} else {
			output["IsSent"] = false
			output["ResponseMessage"] = strings.TrimSpace(redisErr)
		}

		return writeMarketingWhatsappTerminalOutput(data, deps, output, "failed to delete terminal Redis duplicate marketing WhatsApp")
	}

	if campaignDuplicate {
		dupErr := campaignDuplicateError(data)
		// Record a terminal Redis value so redelivery does not see a blank claim.
		if err := deps.UpdateError(data, dupErr); err != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] failed to record campaign-duplicate WhatsApp in Redis: %v", data.Client, data.EventId, err))
			return false, false
		}
		return writeMarketingWhatsappTerminalOutput(data, deps, map[string]interface{}{
			"IsSent":          false,
			"ResponseMessage": dupErr,
		}, "failed to delete campaign-duplicate marketing WhatsApp")
	}

	data.CommId = sdkServices.ResolveCommID(data.CommId, data.Client)
	if !deps.Assign(&data) {
		const inactiveVendorError = "requested vendor is not active"
		if err := deps.UpdateError(data, inactiveVendorError); err != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] failed to record inactive WhatsApp vendor in Redis: %v", data.Client, data.EventId, err))
			return false, false
		}

		return writeMarketingWhatsappTerminalOutput(data, deps, map[string]interface{}{
			"IsSent":          false,
			"ResponseMessage": inactiveVendorError,
		}, "failed to delete WhatsApp rejected for inactive vendor")
	}

	if pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor); pause.HoldQueue() || pause.PausePoll {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold marketing WhatsApp client=%s vendor=%s reason=%s",
			data.Client, data.Vendor, pause.Reason,
		))
		deps.Release(data)
		return false, false
	}

	// SMS marketing inserts SdkSmsInput before send; WA inserts SdkWhatsappInput the same way.
	if deps.WriteInputAudit != nil {
		if dbMappedData == nil {
			dbMappedData = map[string]interface{}{}
		}
		dbMappedData["CommId"] = data.CommId
		_ = deps.WriteInputAudit(data, dbMappedData)
	}

	// Unflagged WeCredit WA uses wecredit_whatsapp_{mobile}. Flagged rows also claim
	// wecredit_whatsapp_{process}_{mobile}. Both are cleared by the 1 AM FlushAll.
	isMessageProcessed, outputData, sendErr := deps.Send(data)
	if sendErr != nil && !isMessageProcessed {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] retryable WhatsApp processing error: %v", data.Client, data.CommId, sendErr))
		deps.Release(data)
		return false, false
	}

	if !isMessageProcessed {
		deps.Release(data)
		return false, false
	}

	if outputData == nil {
		outputData = dbMappedData
	}
	if outputData == nil {
		outputData = map[string]interface{}{}
	}

	responseMessage := mapString(outputData, "ResponseMessage")
	isSent := mapBool(outputData, "IsSent")
	if !isSent {
		if responseMessage == "" && sendErr != nil {
			responseMessage = sendErr.Error()
		}
		if responseMessage == "" {
			responseMessage = "WhatsApp provider rejected the request"
		}
		outputData["ResponseMessage"] = responseMessage
		outputData["IsSent"] = false
		if err := deps.UpdateError(data, responseMessage); err != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] failed to record terminal WhatsApp rejection in Redis: %v", data.Client, data.EventId, err))
			return false, false
		}
	}

	// Dual audit sinks via WriteOutput (MySQL WhatsappOutput + Marketing Output).
	// Production WriteOutput logs sink failures itself (SMS dual-write parity).
	if err := deps.WriteOutput(data, outputData); err != nil {
		return false, false
	}

	deleted, err := deps.Delete(data)
	if !deleted {
		utils.Error(fmt.Errorf("failed to delete terminal marketing WhatsApp: %v", err))
	}

	return true, deleted
}

func handleRCS(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	if isCsvFallbackDispatch(data) {
		return handleCsvFallbackRCS(ctx, data, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	var deleted bool
	var delErr error
	if !AssignVendor(&data) {
		return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
	}

	if pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor); pause.HoldQueue() || pause.PausePoll {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold RCS after vendor assign client=%s vendor=%s reason=%s",
			data.Client, data.Vendor, pause.Reason,
		))
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return false, false
	}

	// RCS input audit belongs to the consumer path. RawCommData is unrelated;
	// disabling that legacy source table must not disable channel-level RCS audit.
	dbMappedData["CommId"] = data.CommId
	asyncCore := zapCashCoreAsyncActive(data.Client, data.Channel)
	zapCashClient := strings.EqualFold(strings.TrimSpace(data.Client), variables.ZapCash)
	var inputErr error
	switch {
	case asyncCore:
		// Core audits enqueue after seal.
	case zapCashClient:
		inputErr = channelHelper.PersistZapCashAuditIfNeeded(data, config.Configs.SdkRcsInputTable, redis.AuditSideInput, dbMappedData)
	default:
		database.InsertRow(data.Client, config.Configs.SdkRcsInputTable, dbMappedData)
	}

	rcsResult, err := rcs.SendRcsByProcess(data)
	if rcsResult.Held {
		utils.Warn(fmt.Sprintf("COMM_SEND_PAUSE held RCS send client=%s commId=%s vendor=%s", data.Client, data.CommId, data.Vendor))
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return false, false
	}
	isMessageProcessed := rcsResult.Processed
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] error in sending RCS: %v", data.Client, data.CommId, err))
		sealZapCashRcsTerminal(data, queueURL, rcsResult)
		if asyncCore && isMessageProcessed {
			if enqueueErr := enqueueZapCashCoreAudits(ctx, data, dbMappedData, rcsResult.OutputAudit); enqueueErr != nil {
				utils.Error(fmt.Errorf("[Client:%s CommId:%s] RCS async audit enqueue failed: %v", data.Client, data.CommId, enqueueErr))
				if !(rcsResult.Accepted && ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount)) {
					releaseZapCashClaimIfUnsent(data, queueURL, rcsResult.Accepted)
					return isMessageProcessed, false
				}
				logForceAckSealedZapCashNearDLQ(msg, data, "rcs_enqueue_fail", redriveMaxReceiveCount)
			}

			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after partial RCS processing: %v", delErr))
			}

			releaseZapCashClaimIfUnsent(data, queueURL, rcsResult.Accepted)
			return isMessageProcessed, deleted
		}

		outputErr := persistRcsOutputAudit(data, rcsResult, zapCashClient)
		if isMessageProcessed {
			if zapCashClient && database.HoldSQSAckAfterAcceptedAudits(rcsResult.Accepted, inputErr, outputErr) {
				if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
					logHeldSQSAckForAudits(data, "RCS", inputErr, outputErr)
					releaseZapCashClaimIfUnsent(data, queueURL, rcsResult.Accepted)
					return isMessageProcessed, false
				}
				logForceAckSealedZapCashNearDLQ(msg, data, "rcs_audit_hold", redriveMaxReceiveCount)
			}

			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after partial RCS processing: %v", delErr))
			}
		} else if isMarketingSMSDispatch(data) {
			releaseMarketingDispatchClaims(data)
		}
		releaseZapCashClaimIfUnsent(data, queueURL, rcsResult.Accepted)
		return isMessageProcessed, deleted
	}

	if ShouldSubmitZapCashMonitoring(data, rcsResult.Accepted) {
		if !monitoring.TrySubmit(monitoring.AcceptedResult{
			Payload:              data,
			ResolvedVendor:       rcsResult.ResolvedVendor,
			ResolvedTemplate:     rcsResult.ResolvedTemplate,
			TemplateVariables:    rcsResult.TemplateVariables,
			SMSFallbackVariables: rcsResult.SMSFallbackVariables,
			TransactionID:        rcsResult.TransactionID,
		}) {
			utils.Warn(fmt.Sprintf("[Client:%s CommId:%s] ZapCash monitoring copy dropped after accepted RCS send for vendor=%s template=%s",
				data.Client, data.CommId, rcsResult.ResolvedVendor, rcsResult.ResolvedTemplate))
		}
	}

	sealZapCashRcsTerminal(data, queueURL, rcsResult)
	if asyncCore {
		if isMessageProcessed {
			if enqueueErr := enqueueZapCashCoreAudits(ctx, data, dbMappedData, rcsResult.OutputAudit); enqueueErr != nil {
				utils.Error(fmt.Errorf("[Client:%s CommId:%s] RCS async audit enqueue failed: %v", data.Client, data.CommId, enqueueErr))
				if !(rcsResult.Accepted && ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount)) {
					releaseZapCashClaimIfUnsent(data, queueURL, rcsResult.Accepted)
					return isMessageProcessed, false
				}
				logForceAckSealedZapCashNearDLQ(msg, data, "rcs_enqueue_fail", redriveMaxReceiveCount)
			}

			deleted, err = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after successful RCS processing: %v", err))
			}
		} else if isMarketingSMSDispatch(data) {
			releaseMarketingDispatchClaims(data)
		}

		releaseZapCashClaimIfUnsent(data, queueURL, rcsResult.Accepted)
		return isMessageProcessed, deleted
	}

	outputErr := persistRcsOutputAudit(data, rcsResult, zapCashClient)
	if isMessageProcessed {
		if zapCashClient && database.HoldSQSAckAfterAcceptedAudits(rcsResult.Accepted, inputErr, outputErr) {
			if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
				logHeldSQSAckForAudits(data, "RCS", inputErr, outputErr)
				releaseZapCashClaimIfUnsent(data, queueURL, rcsResult.Accepted)
				return isMessageProcessed, false
			}
			logForceAckSealedZapCashNearDLQ(msg, data, "rcs_audit_hold", redriveMaxReceiveCount)
		}

		deleted, err = deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete message after successful RCS processing: %v", err))
		}
	} else if isMarketingSMSDispatch(data) {
		releaseMarketingDispatchClaims(data)
	}

	releaseZapCashClaimIfUnsent(data, queueURL, rcsResult.Accepted)
	return isMessageProcessed, deleted
}

func handleSMS(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	if isCsvFallbackSMSDispatch(data) {
		return handleCsvFallbackSMS(ctx, data, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if isApiEngineSMSDispatch(data) {
		return handleApiEngineSMS(ctx, data, sqsClient, queueURL, msg)
	}

	var deleted bool
	var delErr error
	marketing := isMarketingSMSDispatch(data)

	if marketing {
		skipSend, campaignDuplicate, redisTxn, redisErr, claimErr := claimOrSkipMarketingDispatch(data)
		if claimErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] marketing SMS redis claim failed: %v", data.Client, data.EventId, claimErr))
			return false, false
		}

		if skipSend {
			// Blank Redis state means another worker is still in flight. A terminal
			// Redis state is a redelivery and must repair both audit sinks before ACK.
			if strings.TrimSpace(redisTxn) != "" || strings.TrimSpace(redisErr) != "" {
				replayResult := sms.TerminalReplayResult(data, redisTxn, redisErr)
				if marketingAsyncActive(data.Client, data.Channel) {
					persistErr := enqueueMarketingSMS(ctx, data, replayResult.DBData)
					if persistErr != nil {
						utils.Error(fmt.Errorf("async marketing SMS replay persistence failed: %v", persistErr))
						return false, false
					}
					database.InsertRow(data.Client, config.Configs.SmsOutputTable, replayResult.DBData)

					deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
					if !deleted {
						utils.Error(fmt.Errorf("failed to delete async replayed marketing SMS: %v", delErr))
					}
					return true, deleted
				}
				_, trackingErr := RunParallelSMSPostSendWrites(
					func() error {
						database.InsertRow(data.Client, config.Configs.SmsOutputTable, replayResult.DBData)
						return nil
					},
					func() error {
						return recordMarketingSMSTrackingFromRedisSkip(data, redisTxn, redisErr)
					},
				)
				if trackingErr != nil {
					logSMSPostSendPersistenceFailure(data, nil, trackingErr)
					return false, false
				}
			}
			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete duplicate in-flight marketing SMS: %v", delErr))
			}
			return true, deleted
		}

		if campaignDuplicate {
			duplicateError := campaignDuplicateError(data)
			if updErr := channelHelper.UpdateRedisErrorMessage(data, duplicateError); updErr != nil {
				utils.Error(fmt.Errorf("[Client:%s EventId:%s] failed to record campaign-duplicate SMS in Redis: %v", data.Client, data.EventId, updErr))
				return false, false
			}
			if marketingAsyncActive(data.Client, data.Channel) {
				persistErr := enqueueMarketingSMS(ctx, data, map[string]interface{}{
					"Outcome": database.DispatchTrackingSkippedDuplicate, "ResponseMessage": duplicateError,
				})
				if persistErr != nil {
					utils.Error(fmt.Errorf("async campaign-duplicate SMS persistence failed: %v", persistErr))
					return false, false
				}
			} else if trackErr := recordMarketingSMSTracking(data, database.DispatchTrackingSkippedDuplicate, "", duplicateError); trackErr != nil {
				return false, false
			}
			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete campaign-duplicate marketing SMS: %v", delErr))
			}
			return true, deleted
		}

		data.CommId = sdkServices.ResolveCommID(data.CommId, data.Client)
	}

	if !AssignVendor(&data) {
		if marketing {
			const inactiveVendorError = "requested vendor is not active"
			if updErr := channelHelper.UpdateRedisErrorMessage(data, inactiveVendorError); updErr != nil {
				utils.Error(fmt.Errorf("[Client:%s EventId:%s] failed to record inactive vendor in redis: %v", data.Client, data.EventId, updErr))
				return false, false
			}
			if marketingAsyncActive(data.Client, data.Channel) {
				persistErr := enqueueMarketingSMS(ctx, data, map[string]interface{}{"ResponseMessage": inactiveVendorError})
				if persistErr != nil {
					utils.Error(fmt.Errorf("async inactive-vendor SMS persistence failed: %v", persistErr))
					return false, false
				}
			} else if trackErr := recordMarketingSMSTracking(data, database.DispatchTrackingFailed, "", inactiveVendorError); trackErr != nil {
				return false, false
			}
		}
		// Terminal FAILED: keep Redis claims so a replay does not hit the vendor again
		// after tracking already exists.
		return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
	}

	if pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor); pause.HoldQueue() || pause.PausePoll {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold SMS after vendor assign client=%s vendor=%s reason=%s",
			data.Client, data.Vendor, pause.Reason,
		))
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return false, false
	}

	if marketing {
		dbMappedData["CommId"] = data.CommId
		database.InsertRow(data.Client, config.Configs.SdkSmsInputTable, dbMappedData)
	}

	result, err := sms.SendSmsByProcessWithContext(ctx, data)
	if result.Held {
		utils.Warn(fmt.Sprintf("COMM_SEND_PAUSE held SMS send client=%s commId=%s vendor=%s", data.Client, data.CommId, data.Vendor))
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return false, false
	}

	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] error in sending SMS: %v", data.Client, data.CommId, err))
		if marketing && result.AckSQS {
			if marketingAsyncActive(data.Client, data.Channel) {
				if persistErr := enqueueMarketingSMS(ctx, data, result.DBData); persistErr != nil {
					utils.Error(fmt.Errorf("async terminal SMS persistence failed: %v", persistErr))
					return false, false
				}
				database.InsertRow(data.Client, config.Configs.SmsOutputTable, result.DBData)
			} else if trackErr := recordMarketingSMSTrackingFromSend(data, result, err); trackErr != nil {
				return false, false
			}
		}

		if result.Processed && result.AckSQS {
			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after partial SMS processing: %v", delErr))
			}
		} else if marketing && !result.AckSQS {
			releaseMarketingDispatchClaims(data)
		}
		releaseZapCashClaimIfUnsent(data, queueURL, result.DBData["IsSent"] == 1)
		// Processed stays true for a classified provider result. A non-terminal
		// outcome must return false so the worker fallback does not delete it.
		if !result.AckSQS {
			return false, false
		}
		return result.Processed, deleted
	}

	if ShouldSubmitZapCashMonitoring(data, result.Accepted) {
		utils.Info(fmt.Sprintf("[Client:%s CommId:%s Channel:%s] submitting ZapCash monitoring copy for vendor=%s template=%s mobile_tail=%s",
			data.Client, data.CommId, data.Channel, result.ResolvedVendor, result.ResolvedTemplate, monitoring.MaskMobile(data.Mobile)))
		if !monitoring.TrySubmit(monitoring.AcceptedResult{
			Payload:           data,
			ResolvedVendor:    result.ResolvedVendor,
			ResolvedTemplate:  result.ResolvedTemplate,
			TemplateVariables: result.TemplateVariables,
			TransactionID:     result.TransactionID,
		}) {
			utils.Warn(fmt.Sprintf("[Client:%s CommId:%s] ZapCash monitoring copy dropped after accepted SMS send for vendor=%s template=%s",
				data.Client, data.CommId, result.ResolvedVendor, result.ResolvedTemplate))
		}
	}

	// Compliance failures stay terminal only after Marketing SQL Server tracking
	// is stored. The MySQL audit insert is log-only and does not gate ACK.
	if marketing && result.AckSQS && isWeCreditSMSComplianceFailure(result) {
		if marketingAsyncActive(data.Client, data.Channel) {
			persistErr := enqueueMarketingSMS(ctx, data, result.DBData)
			if persistErr != nil {
				utils.Error(fmt.Errorf("async compliance SMS persistence failed: %v", persistErr))
				releaseMarketingDispatchClaims(data)
				return false, false
			}

			database.InsertRow(data.Client, config.Configs.SmsOutputTable, result.DBData)
			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete async compliance SMS: %v", delErr))
			}
			return true, deleted
		}
		_, trackingErr := RunParallelSMSPostSendWrites(
			func() error {
				database.InsertRow(data.Client, config.Configs.SmsOutputTable, result.DBData)
				return nil
			},
			func() error {
				return recordMarketingSMSTrackingFromSend(data, result, nil)
			},
		)

		if trackingErr != nil {
			logSMSPostSendPersistenceFailure(data, nil, trackingErr)
			releaseMarketingDispatchClaims(data)
			return false, false
		}

		if redisErr := channelHelper.UpdateRedisErrorMessage(data, complianceFailureMessage(result)); redisErr != nil {
			utils.Error(fmt.Errorf("[Client:%s SourceRowId:%d] failed to cache compliance result: %v", data.Client, data.SourceRowId, redisErr))
		}

		deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete compliance-blocked marketing SMS after persistence: %v", delErr))
		}

		return true, deleted
	}

	outputWritten := false
	if marketing && result.AckSQS {
		if marketingAsyncActive(data.Client, data.Channel) {
			persistErr := enqueueMarketingSMS(ctx, data, result.DBData)
			if persistErr != nil {
				utils.Error(fmt.Errorf("async marketing SMS persistence failed: %v", persistErr))
				return false, false
			}
			database.InsertRow(data.Client, config.Configs.SmsOutputTable, result.DBData)
			outputWritten = true
		} else {
			_, trackingErr := RunParallelSMSPostSendWrites(
				func() error {
					database.InsertRow(data.Client, config.Configs.SmsOutputTable, result.DBData)
					return nil
				},
				func() error {
					return recordMarketingSMSTrackingFromSend(data, result, nil)
				},
			)
			outputWritten = true
			if trackingErr != nil {
				logSMSPostSendPersistenceFailure(data, nil, trackingErr)
				return false, false
			}
		}
	} else if marketing && !result.AckSQS {
		releaseMarketingDispatchClaims(data)
	}

	if result.AckSQS {
		deleted, err = deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete message after SMS processing: %v", err))
		}
	} else {
		utils.Info(fmt.Sprintf("[Client:%s CommId:%s] retaining SQS message for non-terminal SMS outcome", data.Client, data.CommId))
	}

	if !outputWritten {
		database.InsertRow(data.Client, config.Configs.SmsOutputTable, result.DBData)
	}

	releaseZapCashClaimIfUnsent(data, queueURL, result.DBData["IsSent"] == 1)
	// The worker deletes when processing returns true and the handler did not.
	// Retryable SMS is already classified; leave the SQS message in place.
	if !result.AckSQS {
		return false, false
	}
	return result.Processed, deleted
}

func complianceFailureMessage(result sms.SendSmsResult) string {
	message, _ := result.DBData["ResponseMessage"].(string)
	return strings.TrimSpace(message)
}

// isWeCreditSMSComplianceFailure checks if the given result is a compliance failure for a WeCredit SMS
func isWeCreditSMSComplianceFailure(result sms.SendSmsResult) bool {
	message := complianceFailureMessage(result)
	return strings.Contains(message, "WECREDIT_SMS_CUTOFF") ||
		strings.Contains(message, "WECREDIT_SMS_EXPIRED") ||
		strings.Contains(message, "WECREDIT_SMS_CAMPAIGN_DATE_INVALID")
}

// RunParallelSMSPostSendWrites executes the independent audit writes together
// and waits for both results. Used by marketing SMS and WhatsApp. The caller
// must not acknowledge SQS unless both returned errors are nil.
func RunParallelSMSPostSendWrites(outputWrite, trackingWrite func() error) (outputErr, trackingErr error) {
	var group errgroup.Group
	group.Go(func() error {
		outputErr = outputWrite()
		return outputErr
	})
	group.Go(func() error {
		trackingErr = trackingWrite()
		return trackingErr
	})
	_ = group.Wait()
	return outputErr, trackingErr
}

func logSMSPostSendPersistenceFailure(data sdkModels.CommApiRequestBody, outputErr, trackingErr error) {
	outputStatus := "succeeded"
	if outputErr != nil {
		outputStatus = outputErr.Error()
	}

	trackingStatus := "succeeded"
	if trackingErr != nil {
		trackingStatus = trackingErr.Error()
	}

	utils.Error(fmt.Errorf(
		"[Client:%s CommId:%s EventId:%s] partial post-send persistence failure: sms_output=%s comm_dispatch_tracking=%s",
		data.Client, data.CommId, data.EventId, outputStatus, trackingStatus,
	))
}

func logWhatsappPostSendPersistenceFailure(data sdkModels.CommApiRequestBody, mysqlErr, marketingErr error) {
	mysqlStatus := "succeeded"
	if mysqlErr != nil {
		mysqlStatus = mysqlErr.Error()
	}
	marketingStatus := "succeeded"
	if marketingErr != nil {
		marketingStatus = marketingErr.Error()
	}

	utils.Error(fmt.Errorf(
		"[Client:%s CommId:%s EventId:%s] partial post-send persistence failure: whatsapp_output=%s comm_whatsapp_marketing_output=%s",
		data.Client, data.CommId, data.EventId, mysqlStatus, marketingStatus,
	))
}

func handleEmail(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message) (bool, bool) {
	// delete Mobile from dbMappedData and Add Email in it for successful insertion in email input audit table
	// delete(dbMappedData, "Mobile")
	// dbMappedData["Email"] = data.Email
	// if err := database.InsertData(config.Configs.SdkEmailInputTable, database.DBtechWrite, dbMappedData); err != nil {
	// 	utils.Error(fmt.Errorf("error inserting data into table: %v", err))
	// }
	var deleted bool
	var delErr error
	if !AssignVendor(&data) {
		return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
	}
	if pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor); pause.HoldQueue() || pause.PausePoll {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold Email after vendor assign client=%s vendor=%s reason=%s",
			data.Client, data.Vendor, pause.Reason,
		))
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return false, false
	}
	isMessageProcessed, dbMappedData, err := email.SendEmailByProcess(data)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] error in sending Email: %v", data.Client, data.CommId, err))
		// If processing failed, don't delete message - let it retry after visibility timeout
		// However, if isMessageProcessed is true (partial success), we should delete to prevent duplicates
		if isMessageProcessed {
			deleted, delErr = deleteMessage(ctx, sqsClient, queueURL, msg, data)
			if !deleted {
				utils.Error(fmt.Errorf("failed to delete message after partial Email processing: %v", delErr))
			}
		} else if isMarketingSMSDispatch(data) {
			releaseMarketingDispatchClaims(data)
		}
		releaseZapCashClaimIfUnsent(data, queueURL, dbMappedData["IsSent"] == 1)
		return isMessageProcessed, deleted
	}

	if isMessageProcessed {
		deleted, err = deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete message after successful Email processing: %v", err))
		}
	} else if isMarketingSMSDispatch(data) {
		releaseMarketingDispatchClaims(data)
	}

	delete(dbMappedData, "MobileNumber")
	dbMappedData["Email"] = data.Email

	database.InsertRow(data.Client, config.Configs.EmailOutputTable, dbMappedData)

	releaseZapCashClaimIfUnsent(data, queueURL, dbMappedData["IsSent"] == 1)
	return isMessageProcessed, deleted
}

func deleteMessage(ctx context.Context, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, data sdkModels.CommApiRequestBody) (bool, error) {
	deleteCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	maxAttempts := 5
	backoff := time.Second

	for i := 1; i <= maxAttempts; i++ {
		// Check if context is cancelled or timed out
		select {
		case <-deleteCtx.Done():
			return false, fmt.Errorf("[Client:%s CommId:%s] context cancelled or timed out while deleting message: %v", data.Client, data.CommId, deleteCtx.Err())
		default:
		}

		_, err := sqsClient.DeleteMessageWithContext(deleteCtx, &sqs.DeleteMessageInput{
			QueueUrl:      aws.String(queueURL),
			ReceiptHandle: msg.ReceiptHandle,
		})
		if err == nil {
			utils.Info(fmt.Sprintf("[Client:%s CommId:%s] Message successfully deleted from SQS on attempt %d", data.Client, data.CommId, i))
			return true, nil
		}

		// Log error and retry
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] delete attempt %d/%d failed: %v", data.Client, data.CommId, i, maxAttempts, err))

		// If this is not the last attempt, wait before retrying
		if i < maxAttempts {
			select {
			case <-deleteCtx.Done():
				return false, fmt.Errorf("[Client:%s CommId:%s] context cancelled during backoff: %v", data.Client, data.CommId, deleteCtx.Err())
			case <-time.After(backoff):
				backoff *= 2 // Exponential backoff
			}
		}
	}

	// All attempts failed
	err := fmt.Errorf("[Client:%s CommId:%s] failed to delete SQS message after %d attempts", data.Client, data.CommId, maxAttempts)
	utils.Error(err)
	return false, err
}

func AssignVendor(data *sdkModels.CommApiRequestBody) bool {
	requestedVendor := strings.ToUpper(strings.TrimSpace(data.Vendor))
	if requestedVendor != "" {
		data.Vendor = requestedVendor
		if !channelHelper.IsVendorActive(data.Client, requestedVendor, data.Channel) {
			utils.Error(fmt.Errorf("requested vendor is not active for client: %s, channel: %s, commId: %s", data.Client, data.Channel, data.CommId))
			return false
		}
		utils.Debug(fmt.Sprintf("Preserved requested vendor: %s for client: %s, channel: %s, commId: %s", data.Vendor, data.Client, data.Channel, data.CommId))
		return acceptAssignedVendor(data)
	}

	if data.Client == variables.CreditSea || data.Channel == variables.Email {
		data.Vendor = variables.SINCH
	} else if data.Channel == variables.PUSH {
		// Channel-scoped empty-vendor default (Email→SINCH pattern). No IsVendorActive
		// on this hardcode; ShouldHitVendor in push.Send is the kill switch.
		data.Vendor = variables.FCM
	} else {
		data.Vendor = GetVendorByClientAndChannel(data.Channel, data.Client, data.CommId)
		utils.Debug(fmt.Sprintf("Assigned vendor: %s for client: %s, channel: %s, commId: %s", data.Vendor, data.Client, data.Channel, data.CommId))
	}
	return acceptAssignedVendor(data)
}

func acceptAssignedVendor(data *sdkModels.CommApiRequestBody) bool {
	if strings.EqualFold(strings.TrimSpace(data.Client), variables.TrustFin) &&
		strings.EqualFold(strings.TrimSpace(data.Channel), variables.WhatsApp) &&
		!strings.EqualFold(strings.TrimSpace(data.Vendor), variables.SINCH) {
		utils.Error(fmt.Errorf("trustfin WhatsApp requires SINCH vendor, got %q commId=%s", data.Vendor, data.CommId))
		return false
	}
	if channelHelper.IsTrustfinFamily(data.Client) && strings.EqualFold(strings.TrimSpace(data.Channel), variables.SMS) &&
		(strings.TrimSpace(data.Vendor) == "" || strings.EqualFold(strings.TrimSpace(data.Vendor), "UNKNOWN")) {
		utils.Error(fmt.Errorf("no active SMS vendor configured for client %s commId=%s", data.Client, data.CommId))
		return false
	}
	if strings.EqualFold(strings.TrimSpace(data.Client), variables.TrustFin) &&
		strings.EqualFold(strings.TrimSpace(data.Channel), variables.SMS) &&
		!channelHelper.IsApiEngineSource(data.Source) &&
		!strings.EqualFold(strings.TrimSpace(data.Vendor), variables.PINNACLE) {
		utils.Error(fmt.Errorf("trustfin SMS requires PINNACLE vendor, got %q commId=%s", data.Vendor, data.CommId))
		return false
	}
	return true
}

// AcceptAssignedVendorForTest exposes Trustfin WhatsApp SINCH-only gating for unit tests.
func AcceptAssignedVendorForTest(data *sdkModels.CommApiRequestBody) bool {
	return acceptAssignedVendor(data)
}

func rejectRequestedVendor(ctx context.Context, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message) (bool, bool) {
	releaseZapCashClaimIfUnsent(data, queueURL, false)
	if data.IsMonitorCopy {
		utils.Warn(fmt.Sprintf("ZapCash monitoring copy rejected because pinned vendor is inactive channel=%s stage=%.2f vendor=%s commId=%s",
			data.Channel, data.Stage, data.Vendor, data.CommId))
	}
	deleted, err := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if err != nil {
		utils.Error(fmt.Errorf("failed to delete message rejected for inactive requested vendor: %v", err))
	}
	return true, deleted
}

// ShouldSubmitZapCashMonitoring is the pure production-handler gate. TrySubmit repeats
// the identity checks defensively, but no ineligible result should reach that boundary.
func ShouldSubmitZapCashMonitoring(data sdkModels.CommApiRequestBody, providerAccepted bool) bool {
	if !providerAccepted || data.IsMonitorCopy || !strings.EqualFold(strings.TrimSpace(data.Client), "zapcash") {
		return false
	}

	switch strings.ToUpper(strings.TrimSpace(data.Channel)) {
	case variables.SMS, variables.RCS, variables.WhatsApp:
		return true
	default:
		return false
	}
}

func marketingRedisClaimBlank(redisTxn, redisErr string) bool {
	return strings.TrimSpace(redisTxn) == "" && strings.TrimSpace(redisErr) == ""
}

func isMarketingSMSDispatch(data sdkModels.CommApiRequestBody) bool {
	return strings.EqualFold(strings.TrimSpace(data.Source), "marketing") && data.SourceRowId != 0
}

func isZapCashDirectQueue(queueURL string) bool {
	queueURL = strings.TrimSpace(queueURL)
	if queueURL == "" {
		return false
	}
	for _, z := range ZapCashDirectQueueURLs() {
		if queueURL == z {
			return true
		}
	}
	return false
}

// LenderEventClaimApplies is the EventId claim in front of a channel handler.
// WhatsApp, RCS, SMS, and email claim only on the ZapCash direct queue because
// the other queues still claim inside sdk.Send. PUSH never goes through sdk.Send,
// so it claims on every consumer queue.
func LenderEventClaimApplies(data sdkModels.CommApiRequestBody, queueURL string) bool {
	if data.Channel == variables.PUSH {
		return true
	}
	if isMarketingSMSDispatch(data) {
		return false
	}
	return isZapCashDirectQueue(queueURL)
}

// PushRedeliveryWaits is true when a PUSH redelivery found a live EventId claim
// and must not delete the message or send FCM.
func PushRedeliveryWaits(channel, redisTxn, redisErr string) bool {
	return channel == variables.PUSH && marketingRedisClaimBlank(redisTxn, redisErr)
}

func releaseOwnedEventClaim(ctx context.Context, data sdkModels.CommApiRequestBody, queueURL string) {
	if !LenderEventClaimApplies(data, queueURL) {
		return
	}
	claimID := push.EventClaimID(ctx)
	if claimID == "" {
		releaseZapCashClaimIfUnsent(data, queueURL, false)
		return
	}
	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	if _, err := redis.ReleaseBlankClaimIfOwner(redis.RDB, config.Configs.CommIdempotentKey, redisKey, claimID); err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] failed to release push event claim: %v", data.Client, data.CommId, err))
	}
}

func releaseZapCashClaimIfUnsent(data sdkModels.CommApiRequestBody, queueURL string, sent bool) {
	if sent || !LenderEventClaimApplies(data, queueURL) {
		return
	}
	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	// Keep a ZAPCASH_SEND_CUTOFF seal so a failed SQS delete cannot re-send next day.
	if _, _, errMsg, getErr := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, redisKey, redis.RDB); getErr == nil &&
		strings.Contains(errMsg, "ZAPCASH_SEND_CUTOFF") {
		return
	}
	if err := redis.ReleaseMobileChannelHashField(redis.RDB, config.Configs.CommIdempotentKey, redisKey); err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] failed to release zapcash redis claim: %v", data.Client, data.CommId, err))
	}
}

func zapCashCoreAsyncActive(client, channel string) bool {
	switch strings.ToUpper(strings.TrimSpace(channel)) {
	case variables.RCS, variables.WhatsApp, variables.IVR, variables.PUSH:
		return marketingAsyncActive(client, channel)
	default:
		return false
	}
}

func enqueueZapCashPushAudits(ctx context.Context, data sdkModels.CommApiRequestBody, result push.Result) error {
	// Prefer Fresh so tokens already sync-written on an unfinished attempt are not
	// duplicated. Fall back to OutputAudits for sealed repair (rebuild fills Fresh).
	outputs := result.FreshOutputAudits
	if len(outputs) == 0 {
		outputs = result.OutputAudits
	}

	input := result.InputAudit
	if result.Replayed > 0 {
		// Earlier unfinished attempt already inserted Input via writePushAuditsDurable.
		input = nil
	}

	terminal, err := channelHelper.GetRedisTerminalResult(data)
	if err != nil {
		return fmt.Errorf("read sealed zapcash push terminal: %w", err)
	}

	record, err := persistence.ZapCashPushCoreRecord(data, input, outputs, terminal)
	if errors.Is(err, persistence.ErrMissingHitAt) {
		hitAt := time.Now()
		txn, errMsg := ZapCashPushClaimSeal(result)
		outcome := "rejected"
		if txn != "" {
			outcome = "submitted"
		}

		if sealErr := channelHelper.SealRedisTerminalResult(data, txn, txn, outcome, errMsg, hitAt); sealErr != nil {
			return fmt.Errorf("seal zapcash push terminal timestamp: %w", sealErr)
		}

		terminal.HitAt = hitAt.UTC().Format(time.RFC3339Nano)
		terminal.TransactionId = firstNonBlankPersistenceValue(terminal.TransactionId, txn)
		terminal.ProviderMessageID = firstNonBlankPersistenceValue(terminal.ProviderMessageID, txn)
		terminal.Outcome = outcome
		terminal.ErrorMessage = firstNonBlankPersistenceValue(terminal.ErrorMessage, errMsg)
		record, err = persistence.ZapCashPushCoreRecord(data, result.InputAudit, outputs, terminal)
	}

	if err != nil {
		return err
	}

	_, err = persistence.EnqueueDurably(ctx, record)
	return err
}

func logHeldSQSAckForAudits(data sdkModels.CommApiRequestBody, channel string, inputErr, outputErr error) {
	utils.Error(fmt.Errorf(
		"[Client:%s CommId:%s] holding SQS ack after accepted %s send: input_audit=%v output_audit=%v",
		data.Client, data.CommId, channel, inputErr, outputErr,
	))
}

func writeRcsOutputAuditSync(data sdkModels.CommApiRequestBody, result rcs.SendRcsResult) error {
	if result.OutputAudit == nil {
		return nil
	}
	return channelHelper.PersistZapCashAuditIfNeeded(data, config.Configs.RcsOutputTable, redis.AuditSideOutput, result.OutputAudit)
}

func persistRcsOutputAudit(data sdkModels.CommApiRequestBody, result rcs.SendRcsResult, zapCashClient bool) error {
	if result.OutputAudit == nil {
		return nil
	}
	if zapCashClient {
		return writeRcsOutputAuditSync(data, result)
	}
	database.InsertRow(data.Client, config.Configs.RcsOutputTable, result.OutputAudit)
	return nil
}

func persistWhatsappOutputAudit(data sdkModels.CommApiRequestBody, outputRow map[string]interface{}, zapCashClient bool) error {
	if zapCashClient {
		return channelHelper.PersistZapCashAuditIfNeeded(data, config.Configs.WhatsappOutputTable, redis.AuditSideOutput, outputRow)
	}
	database.InsertRow(data.Client, config.Configs.WhatsappOutputTable, outputRow)
	return nil
}

func sealZapCashRcsTerminal(data sdkModels.CommApiRequestBody, queueURL string, result rcs.SendRcsResult) {
	if !LenderEventClaimApplies(data, queueURL) || !result.Processed {
		return
	}
	outcome := "rejected"
	if result.Accepted {
		outcome = "submitted"
	}
	if err := channelHelper.SealRedisTerminalResult(data, result.TransactionID, result.TransactionID, outcome, result.ResponseMessage, time.Now()); err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] failed to seal RCS redis terminal: %v", data.Client, data.CommId, err))
	}
}

func enqueueZapCashCoreAudits(ctx context.Context, data sdkModels.CommApiRequestBody, input, output map[string]interface{}) error {
	terminal, err := channelHelper.GetRedisTerminalResult(data)
	if err != nil {
		return fmt.Errorf("read sealed zapcash terminal: %w", err)
	}
	record, err := persistence.ZapCashCoreRecord(data, input, output, terminal)
	if errors.Is(err, persistence.ErrMissingHitAt) {
		hitAt := time.Now()
		terminal.TransactionId = firstNonBlankPersistenceValue(terminal.TransactionId, mapStringAudit(output, "TransactionId"))
		terminal.ProviderMessageID = firstNonBlankPersistenceValue(terminal.ProviderMessageID, terminal.TransactionId)
		if terminal.Outcome == "" {
			if terminal.TransactionId != "" || mapBoolAudit(output, "IsSent") {
				terminal.Outcome = "submitted"
			} else {
				terminal.Outcome = "rejected"
			}
		}
		terminal.ErrorMessage = firstNonBlankPersistenceValue(terminal.ErrorMessage, mapStringAudit(output, "ResponseMessage"))
		if sealErr := channelHelper.SealRedisTerminalResult(data, terminal.TransactionId, terminal.ProviderMessageID, terminal.Outcome, terminal.ErrorMessage, hitAt); sealErr != nil {
			return fmt.Errorf("seal zapcash terminal timestamp: %w", sealErr)
		}
		terminal.HitAt = hitAt.UTC().Format(time.RFC3339Nano)
		record, err = persistence.ZapCashCoreRecord(data, input, output, terminal)
	}
	if err != nil {
		return err
	}
	_, err = persistence.EnqueueDurably(ctx, record)
	return err
}

func repairZapCashSealedChannelAudits(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, redisTxn, redisErr string) bool {
	// ivr_attempted means the dial is still in flight. Do not write a false
	// rejection or ACK; leave the message until the claim is sealed.
	if ZapCashIvrClaimInFlight(data.Channel, redisTxn, redisErr) {
		return false
	}

	if dbMappedData == nil {
		dbMappedData = map[string]interface{}{}
	}
	dbMappedData["CommId"] = data.CommId
	accepted := zapCashSealedClaimAccepted(redisTxn, redisErr)

	if strings.EqualFold(strings.TrimSpace(data.Channel), variables.PUSH) {
		return repairZapCashSealedPushAudits(ctx, data, dbMappedData, redisTxn, redisErr, accepted)
	}

	outputRow := map[string]interface{}{
		"CommId":          data.CommId,
		"Vendor":          data.Vendor,
		"MobileNumber":    data.Mobile,
		"TransactionId":   redisTxn,
		"IsSent":          accepted,
		"ResponseMessage": redisErr,
	}
	if strings.TrimSpace(redisErr) == "" && accepted {
		outputRow["ResponseMessage"] = "redelivery audit repair"
	}

	if zapCashCoreAsyncActive(data.Client, data.Channel) {
		if err := enqueueZapCashCoreAudits(ctx, data, dbMappedData, outputRow); err != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s] sealed redelivery async audit enqueue failed: %v", data.Client, data.CommId, err))
			return false
		}
		return true
	}

	inputTable, outputTable := zapCashChannelAuditTables(data.Channel)
	if inputTable == "" || outputTable == "" {
		return true
	}
	inputErr := channelHelper.PersistZapCashAuditIfNeeded(data, inputTable, redis.AuditSideInput, dbMappedData)
	outputErr := channelHelper.PersistZapCashAuditIfNeeded(data, outputTable, redis.AuditSideOutput, outputRow)
	if database.HoldSQSAckAfterAcceptedAudits(accepted, inputErr, outputErr) {
		logHeldSQSAckForAudits(data, data.Channel, inputErr, outputErr)
		return false
	}
	return true
}

func repairZapCashSealedPushAudits(ctx context.Context, data sdkModels.CommApiRequestBody, input map[string]interface{}, redisTxn, redisErr string, accepted bool) bool {
	input = zapCashPushRepairInputAudit(data, input)

	outputs, rebuildErr := push.RebuildTerminalOutputAudits(data)
	if rebuildErr != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s] PUSH sealed redelivery rebuild failed: %v", data.Client, data.CommId, rebuildErr))
		return false
	}
	if len(outputs) == 0 {
		// Fall back only when Redis has no per-token notes (legacy failures).
		outcome := "failed_final"
		if accepted {
			outcome = "submitted"
		}
		errorCode := redisErr
		if strings.TrimSpace(redisErr) == "" && accepted {
			errorCode = "redelivery audit repair"
		}
		outputs = []map[string]interface{}{{
			"CommId": data.CommId, "Vendor": data.Vendor, "EventId": data.EventId,
			"Outcome": outcome, "ProviderMessageId": redisTxn, "ErrorCode": errorCode,
		}}
	}

	if zapCashCoreAsyncActive(data.Client, data.Channel) {
		if err := enqueueZapCashPushAudits(ctx, data, push.Result{
			InputAudit:        input,
			FreshOutputAudits: outputs,
			OutputAudits:      outputs,
		}); err != nil {
			utils.Error(fmt.Errorf("[Client:%s CommId:%s] PUSH sealed redelivery async audit enqueue failed: %v", data.Client, data.CommId, err))
			return false
		}

		return true
	}

	inputTable, outputTable := zapCashChannelAuditTables(data.Channel)
	if inputTable == "" || outputTable == "" {
		return true
	}

	inputErr := channelHelper.PersistZapCashAuditIfNeeded(data, inputTable, redis.AuditSideInput, input)
	outputErr := persistZapCashPushOutputAuditsSync(data, outputTable, outputs)
	if database.HoldSQSAckAfterAcceptedAudits(accepted, inputErr, outputErr) {
		logHeldSQSAckForAudits(data, data.Channel, inputErr, outputErr)
		return false
	}

	return true
}

// zapCashPushRepairInputAudit projects the generic request DB map onto the
// columns supported by Core.PushInputAuditTable. Sealed-message repair starts
// before normal PUSH routing, so its source map contains unrelated request
// columns such as Mobile and AzureIdempotencyKey.
func zapCashPushRepairInputAudit(data sdkModels.CommApiRequestBody, source map[string]interface{}) map[string]interface{} {
	templateName := mapString(source, "TemplateName")
	if templateName == "" {
		templateName = strings.TrimSpace(data.TemplateReference)
	}

	vendor := mapString(source, "Vendor")
	if vendor == "" {
		vendor = strings.TrimSpace(data.Vendor)
	}
	if vendor == "" {
		vendor = "FCM"
	}

	return map[string]interface{}{
		"CommId":       strings.TrimSpace(data.CommId),
		"EventId":      strings.TrimSpace(data.EventId),
		"Client":       strings.TrimSpace(data.Client),
		"ProcessName":  strings.TrimSpace(data.ProcessName),
		"Stage":        data.Stage,
		"Vendor":       vendor,
		"TemplateName": templateName,
		"DeviceCount":  len(data.DeviceTokens),
		"CreatedOn":    time.Now().UTC(),
	}
}

// persistZapCashPushOutputAuditsSync inserts every token Output row once, then
// stamps a single outputAuditWritten flag. Per-row PersistZapCashAuditIfNeeded
// would mark after the first token and skip the rest.
func persistZapCashPushOutputAuditsSync(data sdkModels.CommApiRequestBody, outputTable string, outputs []map[string]interface{}) error {
	if len(outputs) == 0 {
		return nil
	}

	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	written, err := redis.IsAuditSideWritten(redis.RDB, config.Configs.CommIdempotentKey, redisKey, redis.AuditSideOutput)
	if err != nil {
		return err
	}

	if written {
		return nil
	}

	for _, output := range outputs {
		if err := database.InsertRowSync(data.Client, outputTable, output); err != nil {
			return err
		}
	}

	return channelHelper.MarkChannelAuditSideWritten(data, redis.AuditSideOutput)
}

// zapCashSealedClaimAccepted is true when the sealed Redis claim records a
// provider accept (transaction id, or IVR's txn-less ivr_accepted marker).
func zapCashSealedClaimAccepted(redisTxn, redisErr string) bool {
	if strings.TrimSpace(redisTxn) != "" {
		return true
	}

	return strings.TrimSpace(redisErr) == "ivr_accepted"
}

// ZapCashIvrClaimInFlight is true while IVR has stamped ivr_attempted and has
// not yet written a terminal transactionId or outcome marker.
func ZapCashIvrClaimInFlight(channel, redisTxn, redisErr string) bool {
	if !strings.EqualFold(strings.TrimSpace(channel), variables.IVR) {
		return false
	}

	return strings.TrimSpace(redisTxn) == "" && strings.TrimSpace(redisErr) == "ivr_attempted"
}

func zapCashChannelAuditTables(channel string) (inputTable, outputTable string) {
	switch strings.ToUpper(strings.TrimSpace(channel)) {
	case variables.RCS:
		return config.Configs.SdkRcsInputTable, config.Configs.RcsOutputTable
	case variables.WhatsApp:
		return config.Configs.SdkWhatsappInputTable, config.Configs.WhatsappOutputTable
	case variables.IVR:
		return config.Configs.SdkIvrInputTable, config.Configs.IvrOutputTable
	case variables.PUSH:
		return config.Configs.PushInputAuditTable, config.Configs.PushOutputTable
	default:
		return "", ""
	}
}

func copyAuditMap(row map[string]interface{}) map[string]interface{} {
	if row == nil {
		return nil
	}
	copied := make(map[string]interface{}, len(row))
	for key, value := range row {
		copied[key] = value
	}
	return copied
}

func mapStringAudit(values map[string]interface{}, key string) string {
	if values == nil || values[key] == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(values[key]))
}

func mapBoolAudit(values map[string]interface{}, key string) bool {
	switch value := values[key].(type) {
	case bool:
		return value
	case int:
		return value == 1
	case int64:
		return value == 1
	case float64:
		return value == 1
	case string:
		return strings.TrimSpace(value) == "1" || strings.EqualFold(strings.TrimSpace(value), "true")
	default:
		return false
	}
}

// ZapCashBlankClaimShouldReclaim is true when a redelivery finds a claim that
// never recorded a transaction id or an error. The first receive keeps that
// blank field so a live worker is not interrupted.
func ZapCashBlankClaimShouldReclaim(redisTxn, redisErr string, receiveCount int) bool {
	return marketingRedisClaimBlank(redisTxn, redisErr) && receiveCount > 1
}

// ShouldReclaimBlankZapCashClaim reclaims a blank field once SQS has
// redelivered it. A stamp such as ivr_attempted is not blank, so a call that
// already started is not dialed again.
func ShouldReclaimBlankZapCashClaim(_, redisTxn, redisErr string, receiveCount int) bool {
	return ZapCashBlankClaimShouldReclaim(redisTxn, redisErr, receiveCount)
}

func claimOrSkipLenderSend(data sdkModels.CommApiRequestBody) (skipSend bool, redisTxn, redisErr string, err error) {
	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	exists, txn, errMsg, err := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, redisKey, redis.RDB)
	if err != nil {
		return false, "", "", err
	}
	if exists {
		return true, txn, errMsg, nil
	}
	if setErr := redis.SetMobileChannelKey(redis.RDB, config.Configs.CommIdempotentKey, redisKey); setErr != nil {
		if strings.Contains(setErr.Error(), "already exists") {
			_, txn, errMsg, getErr := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, redisKey, redis.RDB)
			if getErr != nil {
				return false, "", "", getErr
			}
			return true, txn, errMsg, nil
		}
		return false, "", "", setErr
	}
	return false, "", "", nil
}

// ZapCashDirectInputAuditTable is the input audit written on AWS_ZAPCASH_QUEUE_URL
// before the channel handler runs. WhatsApp and RCS already insert their input
// rows in the handler, so they are omitted here.
func ZapCashDirectInputAuditTable(channel string) string {
	switch channel {
	case variables.SMS:
		return config.Configs.SdkSmsInputTable
	case variables.Email:
		return config.Configs.SdkEmailInputTable
	default:
		return ""
	}
}

func isMarketingWPDispatch(data sdkModels.CommApiRequestBody) bool {
	return strings.EqualFold(strings.TrimSpace(data.Source), "marketing") && data.SourceRowId != 0
}

// ClaimOrSkipMarketingDispatchForTest exposes claimOrSkipMarketingDispatch.
func ClaimOrSkipMarketingDispatchForTest(data sdkModels.CommApiRequestBody) (skipSend, campaignDuplicate bool, redisTxn, redisErr string, err error) {
	return claimOrSkipMarketingDispatch(data)
}

func claimOrSkipMarketingDispatch(data sdkModels.CommApiRequestBody) (skipSend, campaignDuplicate bool, redisTxn, redisErr string, err error) {
	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	exists, txn, errMsg, err := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, redisKey, redis.RDB)
	if err != nil {
		return false, false, "", "", err
	}

	// Pre-scoping WeCredit claims may live under bare marketing-{id} or
	// marketing-{id}_{CHANNEL}. Any legacy existence — including a blank
	// in-flight claim — must skip/reclaim like the scoped path; ignoring a
	// non-terminal legacy field lets a new client-scoped claim double-send.
	if !exists {
		for _, legacyField := range channelHelper.LegacyMarketingClaimFields(redis.RDB, data) {
			legacyExists, legacyTxn, legacyErr, getErr := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, legacyField, redis.RDB)
			if getErr != nil {
				return false, false, "", "", getErr
			}

			if !legacyExists {
				continue
			}

			legacyErrLower := strings.ToLower(strings.TrimSpace(legacyErr))
			if strings.TrimSpace(legacyTxn) == "" && strings.Contains(legacyErrLower, "shouldhitvendor is off") && channelHelper.ShouldHitVendor(data.Client, data.Channel) {
				if relErr := redis.ReleaseMobileChannelHashField(redis.RDB, config.Configs.CommIdempotentKey, legacyField); relErr != nil {
					return false, false, "", "", relErr
				}
				utils.Info(fmt.Sprintf("Reclaimed stale shouldHitVendor legacy redis block for EventId=%s field=%s (previous: %s)", data.EventId, legacyField, legacyErr))
				continue
			}

			return true, false, legacyTxn, legacyErr, nil
		}
	}

	if exists {
		errLower := strings.ToLower(strings.TrimSpace(errMsg))
		if strings.TrimSpace(txn) == "" && strings.Contains(errLower, "shouldhitvendor is off") && channelHelper.ShouldHitVendor(data.Client, data.Channel) {
			if relErr := redis.ReleaseMobileChannelHashField(redis.RDB, config.Configs.CommIdempotentKey, redisKey); relErr != nil {
				return false, false, "", "", relErr
			}

			utils.Info(fmt.Sprintf("Reclaimed stale shouldHitVendor redis block for EventId=%s (previous: %s)", data.EventId, errMsg))
			exists = false
		} else {
			return true, false, txn, errMsg, nil
		}
	}

	if !exists {
		if setErr := redis.SetMobileChannelKey(redis.RDB, config.Configs.CommIdempotentKey, redisKey); setErr != nil {
			if strings.Contains(setErr.Error(), "already exists") {
				_, txn, errMsg, getErr := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, redisKey, redis.RDB)
				if getErr != nil {
					return false, false, "", "", getErr
				}
				return true, false, txn, errMsg, nil
			}
			return false, false, "", "", setErr
		}
	}
	if !channelHelper.IsCampaignDayCapRequest(data) {
		return false, false, "", "", nil
	}

	if channelHelper.SkipsWeCreditWhatsappMobileDayCap(data) {
		_, err := channelHelper.ClaimFlaggedWeCreditWhatsapp(redis.RDB, data)
		if err != nil {
			if errors.Is(err, channelHelper.ErrWhatsappProcessRequired) || errors.Is(err, channelHelper.ErrWhatsappAlreadySentForProcess) {
				return false, true, "", "", nil
			}

			_ = redis.ReleaseMobileChannelHashField(redis.RDB, config.Configs.CommIdempotentKey, redisKey)
			return false, false, "", "", err
		}

		return false, false, "", "", nil
	}

	owned, claimErr := claimCampaignSend(data)
	if claimErr != nil {
		_ = redis.ReleaseMobileChannelHashField(redis.RDB, config.Configs.CommIdempotentKey, redisKey)
		return false, false, "", "", claimErr
	}
	return false, !owned, "", "", nil
}

// An EventId retains its campaign slot across redelivery; another EventId cannot take it.
func claimCampaignSend(data sdkModels.CommApiRequestBody) (bool, error) {
	key := channelHelper.GenerateMarketingCampaignDedupKey(data)
	eventID := strings.TrimSpace(data.EventId)
	claimed, err := redis.ClaimMarketingCampaignDedupKey(redis.RDB, key, eventID)
	if err != nil || claimed {
		return claimed, err
	}
	owner, err := redis.RDB.Get(context.Background(), key).Result()
	if errors.Is(err, goredis.Nil) {
		// The previous owner released between SET NX and GET. Retry via SQS.
		return false, fmt.Errorf("campaign claim disappeared")
	}
	return owner == eventID, err
}

func releaseMarketingDispatchClaims(data sdkModels.CommApiRequestBody) {
	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	_, _ = redis.ReclaimBlankMobileChannelKey(redis.RDB, config.Configs.CommIdempotentKey, redisKey)
	if channelHelper.SkipsWeCreditWhatsappMobileDayCap(data) {
		channelHelper.ReleaseFlaggedWeCreditWhatsapp(redis.RDB, data)
		return
	}
	if channelHelper.IsCampaignDayCapRequest(data) {
		_ = redis.ReleaseMarketingCampaignDedupKeyIfValue(redis.RDB, channelHelper.GenerateMarketingCampaignDedupKey(data), strings.TrimSpace(data.EventId))
	}
}

func campaignDuplicateError(data sdkModels.CommApiRequestBody) string {
	return channelHelper.CampaignDuplicateMessage(data)
}

// recordBlankMarketingWhatsappClaim records a blank marketing WhatsApp claim.
func recordBlankMarketingWhatsappClaim(data sdkModels.CommApiRequestBody, msg *sqs.Message, redriveMaxReceiveCount int) {
	receiveCount := approximateReceiveCount(msg)
	fields := map[string]interface{}{
		"reason":                  "blank_redis_claim",
		"lane":                    "wecredit-whatsapp",
		"client":                  strings.ToLower(strings.TrimSpace(data.Client)),
		"eventId":                 strings.TrimSpace(data.EventId),
		"sourceRowId":             data.SourceRowId,
		"sqsMessageId":            aws.StringValue(messageID(msg)),
		"approximateReceiveCount": receiveCount,
	}

	raw, err := json.Marshal(fields)
	if err == nil {
		utils.Error(errors.New(string(raw)))
	}

	metrics.CountByReason("MarketingWhatsappBlankRedisClaim", "wecredit-whatsapp", "blank_redis_claim", 1)
	metrics.CountByReason("MarketingWhatsappRetry", "wecredit-whatsapp", "blank_redis_claim", 1)

	// Check if the message should be emitted to the DLQ.
	if ShouldEmitWhatsappDLQImminent(msg, redriveMaxReceiveCount) {
		metrics.CountByReason("MarketingWhatsappDLQImminent", "wecredit-whatsapp", "blank_redis_claim", 1)
	}
}

func ShouldEmitWhatsappDLQImminent(msg *sqs.Message, redriveMaxReceiveCount int) bool {
	return redriveMaxReceiveCount > 0 && approximateReceiveCount(msg) >= redriveMaxReceiveCount
}

func messageID(msg *sqs.Message) *string {
	if msg == nil {
		return nil
	}
	return msg.MessageId
}

func approximateReceiveCount(msg *sqs.Message) int {
	if msg == nil || msg.Attributes == nil {
		return 1
	}
	count, err := strconv.Atoi(strings.TrimSpace(aws.StringValue(msg.Attributes["ApproximateReceiveCount"])))
	if err != nil || count < 1 {
		return 1
	}
	return count
}

func mapString(data map[string]interface{}, key string) string {
	if data == nil {
		return ""
	}
	value, _ := data[key].(string)
	return strings.TrimSpace(value)
}

func mapBool(data map[string]interface{}, key string) bool {
	if data == nil {
		return false
	}
	switch value := data[key].(type) {
	case bool:
		return value
	case int:
		return value == 1
	case int64:
		return value == 1
	case float64:
		return value == 1
	default:
		return false
	}
}

// MapMarketingWhatsappOutput projects SDK send DBData onto CommWhatsappMarketingOutput columns.
func MapMarketingWhatsappOutput(data sdkModels.CommApiRequestBody, output map[string]interface{}) map[string]interface{} {
	row := map[string]interface{}{
		"SourceRowId":    data.SourceRowId,
		"EventId":        data.EventId,
		"CommId":         data.CommId,
		"Mobile":         data.Mobile,
		"Vendor":         data.Vendor,
		"Process":        data.ProcessName,
		"Client":         data.Client,
		"TemplateName":   data.TemplateReference,
		"AppId":          data.AppId,
		"Tag1":           data.Tag1,
		"Tag2":           data.Tag2,
		"DynamicMobile":  data.DynamicMobile,
		"VariablesValue": data.TemplateVariableValues,
		"HitTime":        time.Now(),
	}

	if !data.ScheduledAt.IsZero() {
		row["ScheduledAt"] = data.ScheduledAt
	}

	if output != nil {
		if v, ok := output["AppId"]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				row["AppId"] = strings.TrimSpace(s)
			}
		}

		if v, ok := output["TransactionId"]; ok {
			row["TransactionId"] = v
			row["MessageId"] = v
		}

		if v, ok := output["ResponseMessage"]; ok {
			row["ResponseMessage"] = v
		}

		if v, ok := output["IsSent"]; ok {
			row["IsSent"] = mapBool(output, "IsSent") || v == 1 || v == true || v == "1"
		}

		if v, ok := output["RawPayload"]; ok {
			row["RawPayload"] = v
		}

		if v, ok := output["RawResponse"]; ok {
			row["RawResponse"] = v
		}

		if v, ok := output["MobileNumber"]; ok {
			if mobile, _ := row["Mobile"].(string); strings.TrimSpace(mobile) == "" {
				row["Mobile"] = v
			}
		}
	}

	return row
}

// MapMarketingWhatsappMysqlOutput projects terminal WA outcomes onto MySQL WhatsappOutputTable
// columns (lender-shaped audit). Used alongside CommWhatsappMarketingOutput — SMS parity
// with SmsOutputTable + tracking.
func MapMarketingWhatsappMysqlOutput(data sdkModels.CommApiRequestBody, output map[string]interface{}) map[string]interface{} {
	row := map[string]interface{}{
		"CommId":       data.CommId,
		"Vendor":       data.Vendor,
		"MobileNumber": data.Mobile,
		"IsSent":       false,
	}

	if name := strings.TrimSpace(data.TemplateReference); name != "" {
		row["TemplateName"] = name
	}
	if output == nil {
		return row
	}

	if v, ok := output["CommId"]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			row["CommId"] = strings.TrimSpace(s)
		}
	}

	if v, ok := output["Vendor"]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			row["Vendor"] = strings.TrimSpace(s)
		}
	}

	if v, ok := output["MobileNumber"]; ok {
		row["MobileNumber"] = v
	} else if v, ok := output["Mobile"]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			row["MobileNumber"] = strings.TrimSpace(s)
		}
	}

	if v, ok := output["TransactionId"]; ok {
		row["TransactionId"] = v
	}

	if v, ok := output["ResponseMessage"]; ok {
		row["ResponseMessage"] = v
	}

	if v, ok := output["TemplateName"]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			row["TemplateName"] = strings.TrimSpace(s)
		}
	}

	if v, ok := output["PaymentLink"]; ok {
		row["PaymentLink"] = v
	}

	if _, ok := output["IsSent"]; ok {
		row["IsSent"] = mapBool(output, "IsSent") || output["IsSent"] == 1 || output["IsSent"] == true || output["IsSent"] == "1"
	}

	return row
}

// MapWhatsappMysqlOutput restricts the lender-shaped audit write to columns
// supported by the legacy MySQL WhatsappOutputTable. Provider raw payloads and
// marketing AppId are persisted by the marketing SQL output sink instead.
func MapWhatsappMysqlOutput(output map[string]interface{}) map[string]interface{} {
	row := make(map[string]interface{}, 8)
	for _, column := range []string{
		"CommId",
		"Vendor",
		"MobileNumber",
		"IsSent",
		"TransactionId",
		"ResponseMessage",
		"PaymentLink",
		"TemplateName",
	} {
		if value, ok := output[column]; ok {
			row[column] = value
		}
	}
	return row
}

// recordMarketingSMSTrackingFromRedisSkip writes tracking when Redis already has a
// terminal result from an earlier send (no vendor call). Blank Redis is in-flight:
// the first copy still owns the tracking insert.
func recordMarketingSMSTrackingFromRedisSkip(data sdkModels.CommApiRequestBody, redisTxn, redisErr string) error {
	txn := strings.TrimSpace(redisTxn)
	errMsg := strings.TrimSpace(redisErr)
	if txn == "" && errMsg == "" {
		return nil
	}
	outcome := database.DispatchTrackingSent
	if txn == "" {
		outcome = database.DispatchTrackingFailed
	} else {
		errMsg = ""
	}
	return recordMarketingSMSTracking(data, outcome, txn, errMsg)
}

func recordMarketingSMSTrackingFromSend(data sdkModels.CommApiRequestBody, result sms.SendSmsResult, sendErr error) error {
	txn, _ := result.DBData["TransactionId"].(string)
	errMsg, _ := result.DBData["ResponseMessage"].(string)
	if sendErr != nil && errMsg == "" {
		errMsg = sendErr.Error()
	}
	status := database.DispatchTrackingFailed
	if result.DBData["IsSent"] == 1 {
		status = database.DispatchTrackingSent
		errMsg = ""
	}
	return recordMarketingSMSTracking(data, status, txn, errMsg)
}

func recordMarketingSMSTracking(data sdkModels.CommApiRequestBody, outcome, transactionId, errorMessage string) error {
	inputTable, trackingTable := config.MarketingSMSTablesForClient(data.Client)
	err := database.InsertCommDispatchTracking(database.MarketingDBForClient(data.Client), inputTable, trackingTable, database.CommDispatchTrackingRow{
		Source:            data.Source,
		SourceRowId:       data.SourceRowId,
		Channel:           "SMS",
		Client:            data.Client,
		Vendor:            data.Vendor,
		Process:           data.ProcessName,
		EventId:           data.EventId,
		CommId:            data.CommId,
		TransactionId:     transactionId,
		Outcome:           outcome,
		ErrorMessage:      errorMessage,
		TemplateReference: data.TemplateReference,
	})
	if errors.Is(err, database.ErrDispatchTrackingAlreadyExists) {
		utils.Info(fmt.Sprintf("dispatch tracking already recorded for sourceRowId=%d", data.SourceRowId))
		return nil
	}

	if errors.Is(err, database.ErrDispatchSourceAlreadyTerminal) {
		utils.Info(fmt.Sprintf("dispatch source already terminal sourceRowId=%d; preserving first terminal outcome", data.SourceRowId))
		return nil
	}

	if err != nil {
		utils.Error(fmt.Errorf("failed to insert dispatch tracking sourceRowId=%d: %v", data.SourceRowId, err))
		return err
	}
	return nil
}

func marketingAsyncActive(client, channel string) bool {
	return persistence.AsyncEnabled(client, channel) && persistence.WriterActive(client, channel)
}

func enqueueMarketingSMS(ctx context.Context, data sdkModels.CommApiRequestBody, output map[string]interface{}) error {
	terminal, err := channelHelper.GetRedisTerminalResult(data)
	if err != nil {
		return fmt.Errorf("read sealed SMS terminal: %w", err)
	}

	record, err := persistence.MarketingSMSRecord(data, output, terminal)
	if errors.Is(err, persistence.ErrMissingHitAt) {
		hitAt := time.Now()
		terminal.TransactionId = firstNonBlankPersistenceValue(terminal.TransactionId, mapStringAudit(output, "TransactionId"))
		terminal.ProviderMessageID = firstNonBlankPersistenceValue(terminal.ProviderMessageID, terminal.TransactionId)
		terminal.Outcome = firstNonBlankPersistenceValue(terminal.Outcome, mapStringAudit(output, "Outcome"))
		if terminal.Outcome == "" {
			if terminal.TransactionId != "" {
				terminal.Outcome = "submitted"
			} else {
				terminal.Outcome = "rejected"
			}
		}

		terminal.ErrorMessage = firstNonBlankPersistenceValue(terminal.ErrorMessage, mapStringAudit(output, "ResponseMessage"))
		if sealErr := channelHelper.SealRedisTerminalResult(data, terminal.TransactionId, terminal.ProviderMessageID, terminal.Outcome, terminal.ErrorMessage, hitAt); sealErr != nil {
			return fmt.Errorf("seal SMS terminal timestamp: %w", sealErr)
		}

		terminal.HitAt = hitAt.UTC().Format(time.RFC3339Nano)
		record, err = persistence.MarketingSMSRecord(data, output, terminal)
	}

	if err != nil {
		return err
	}

	_, err = persistence.EnqueueDurably(ctx, record)
	return err
}

func enqueueMarketingWhatsapp(ctx context.Context, data sdkModels.CommApiRequestBody, output map[string]interface{}) error {
	terminal, err := channelHelper.GetRedisTerminalResult(data)
	if err != nil {
		return fmt.Errorf("read sealed WhatsApp terminal: %w", err)
	}

	record, err := persistence.MarketingWhatsappRecord(data, output, terminal)
	if errors.Is(err, persistence.ErrMissingHitAt) {
		hitAt := time.Now()
		terminal.TransactionId = firstNonBlankPersistenceValue(terminal.TransactionId, mapStringAudit(output, "TransactionId"))
		terminal.ProviderMessageID = firstNonBlankPersistenceValue(terminal.ProviderMessageID, terminal.TransactionId)
		terminal.Outcome = firstNonBlankPersistenceValue(terminal.Outcome, mapStringAudit(output, "Outcome"))
		if terminal.Outcome == "" {
			if terminal.TransactionId != "" {
				terminal.Outcome = "submitted"
			} else {
				terminal.Outcome = "rejected"
			}
		}

		terminal.ErrorMessage = firstNonBlankPersistenceValue(terminal.ErrorMessage, mapStringAudit(output, "ResponseMessage"))
		if sealErr := channelHelper.SealRedisTerminalResult(data, terminal.TransactionId, terminal.ProviderMessageID, terminal.Outcome, terminal.ErrorMessage, hitAt); sealErr != nil {
			return fmt.Errorf("seal WhatsApp terminal timestamp: %w", sealErr)
		}

		terminal.HitAt = hitAt.UTC().Format(time.RFC3339Nano)
		record, err = persistence.MarketingWhatsappRecord(data, output, terminal)
	}

	if err != nil {
		return err
	}

	_, err = persistence.EnqueueDurably(ctx, record)
	return err
}

func firstNonBlankPersistenceValue(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || strings.EqualFold(value, "<nil>") {
			continue
		}
		return value
	}

	return ""
}
