package consumerServices_test

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/wecredit/communication-sdk/config"
	push "github.com/wecredit/communication-sdk/internal/channels/push"
	services "github.com/wecredit/communication-sdk/internal/services/consumerServices"
	"github.com/wecredit/communication-sdk/sdk/models"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

func TestConsumerQueueURLs(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs = models.Config{
		AwsQueueUrl:                 "https://sqs.example/priority",
		AwsWeCreditSmsQueueUrl:      "",
		AwsWeCreditWhatsappQueueUrl: "",
	}
	got := services.ConsumerQueueURLs()
	if len(got) != 1 || got[0] != "https://sqs.example/priority" {
		t.Fatalf("legacy only: %#v", got)
	}

	config.Configs.AwsWeCreditSmsQueueUrl = "https://sqs.example/wecredit-sms"
	got = services.ConsumerQueueURLs()
	if len(got) != 2 || got[0] != "https://sqs.example/priority" || got[1] != "https://sqs.example/wecredit-sms" {
		t.Fatalf("both queues: %#v", got)
	}

	config.Configs.AwsWeCreditSmsQueueUrl = "https://sqs.example/priority"
	got = services.ConsumerQueueURLs()
	if len(got) != 1 {
		t.Fatalf("dedupe: %#v", got)
	}

	config.Configs.AwsWeCreditSmsQueueUrl = "https://sqs.example/wecredit-sms"
	config.Configs.AwsWeCreditWhatsappQueueUrl = "https://sqs.example/wecredit-whatsapp"
	got = services.ConsumerQueueURLs()
	if len(got) != 3 || got[2] != "https://sqs.example/wecredit-whatsapp" {
		t.Fatalf("WhatsApp queue missing: %#v", got)
	}

	config.Configs.AwsZapCashQueueUrl = "https://sqs.example/zapcash"
	config.Configs.AwsZapCashWhatsappQueueUrl = "https://sqs.example/zapcash-wa"
	config.Configs.AwsZapCashRcsQueueUrl = "https://sqs.example/zapcash-rcs"
	config.Configs.AwsZapCashIvrQueueUrl = "https://sqs.example/zapcash-ivr"
	config.Configs.AwsZapCashPushQueueUrl = "https://sqs.example/zapcash-push"
	got = services.ConsumerQueueURLs()
	if len(got) != 8 {
		t.Fatalf("ZapCash channel queues missing: %#v", got)
	}
	zapURLs := services.ZapCashDirectQueueURLs()
	if len(zapURLs) != 5 {
		t.Fatalf("ZapCashDirectQueueURLs = %#v, want 5", zapURLs)
	}
	client, channel := services.QueuePersistenceLaneForTest("https://sqs.example/zapcash-wa")
	if client != "zapcash" || channel != "whatsapp" {
		t.Fatalf("WA lane = %s:%s", client, channel)
	}

	config.Configs.AwsTrustfinWhatsappQueueUrl = "https://sqs.example/trustfin-whatsapp"
	got = services.ConsumerQueueURLs()
	if len(got) != 9 {
		t.Fatalf("TrustFin WhatsApp queue missing: %#v", got)
	}
	tfClient, tfChannel := services.QueuePersistenceLaneForTest("https://sqs.example/trustfin-whatsapp")
	if tfClient != "trustfin" || tfChannel != "whatsapp" {
		t.Fatalf("TrustFin WA lane = %s:%s", tfClient, tfChannel)
	}

	config.Configs.AwsWeCreditCsvWhatsappQueueUrl = "https://sqs.example/wecredit-csv-whatsapp"
	got = services.ConsumerQueueURLs()
	if len(got) != 10 {
		t.Fatalf("CSV WhatsApp queue missing: %#v", got)
	}
	csvClient, csvChannel := services.QueuePersistenceLaneForTest("https://sqs.example/wecredit-csv-whatsapp")
	if csvClient != "wecredit" || csvChannel != "whatsapp" {
		t.Fatalf("CSV WA lane = %s:%s", csvClient, csvChannel)
	}
}

func TestValidateConsumerQueueURLsRejectsZapCashLegacyCollision(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	shared := "https://sqs.example/shared"
	for _, tc := range []struct {
		name string
		set  func()
	}{
		{
			name: "legacy queue",
			set: func() {
				config.Configs.AwsQueueUrl = " " + shared + " "
				config.Configs.AwsWeCreditSmsQueueUrl = ""
				config.Configs.AwsWeCreditWhatsappQueueUrl = ""
			},
		},
		{
			name: "WeCredit SMS queue",
			set: func() {
				config.Configs.AwsQueueUrl = ""
				config.Configs.AwsWeCreditSmsQueueUrl = shared
				config.Configs.AwsWeCreditWhatsappQueueUrl = ""
			},
		},
		{
			name: "WeCredit WhatsApp queue",
			set: func() {
				config.Configs.AwsQueueUrl = ""
				config.Configs.AwsWeCreditSmsQueueUrl = ""
				config.Configs.AwsWeCreditWhatsappQueueUrl = shared
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.Configs.AwsZapCashQueueUrl = shared
			tc.set()
			if err := services.ValidateConsumerQueueURLs(); err == nil {
				t.Fatal("accepted shared consumer and ZapCash queue URL")
			}
		})
	}

	config.Configs.AwsQueueUrl = "https://sqs.example/legacy"
	config.Configs.AwsWeCreditSmsQueueUrl = "https://sqs.example/sms"
	config.Configs.AwsWeCreditWhatsappQueueUrl = "https://sqs.example/whatsapp"
	config.Configs.AwsZapCashQueueUrl = "https://sqs.example/zapcash"
	config.Configs.AwsZapCashWhatsappQueueUrl = ""
	config.Configs.AwsZapCashRcsQueueUrl = ""
	config.Configs.AwsZapCashIvrQueueUrl = ""
	config.Configs.AwsZapCashPushQueueUrl = ""
	config.Configs.AwsTrustfinWhatsappQueueUrl = ""
	if err := services.ValidateConsumerQueueURLs(); err != nil {
		t.Fatalf("rejected distinct queue URLs: %v", err)
	}
}

func TestQueueLaneRejectsClientTrustfinIsolation(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs.AwsTrustfinWhatsappQueueUrl = "https://sqs.example/trustfin-whatsapp"
	config.Configs.AwsWeCreditWhatsappQueueUrl = "https://sqs.example/wecredit-whatsapp"

	if !services.QueueLaneRejectsClient("https://sqs.example/trustfin-whatsapp", "wecredit") {
		t.Fatal("WeCredit payload on Trustfin queue must be rejected")
	}
	if services.QueueLaneRejectsClient("https://sqs.example/trustfin-whatsapp", "trustfin") {
		t.Fatal("Trustfin payload on Trustfin queue must be accepted")
	}
	if services.QueueLaneRejectsClient("https://sqs.example/trustfin-whatsapp", " TrustFin ") {
		t.Fatal("trimmed Trustfin client must be accepted")
	}
	if services.QueueLaneRejectsClient("https://sqs.example/unknown", "wecredit") {
		t.Fatal("non-lane queue must not reject by client")
	}
}

func TestQueueLaneRejectsCsvFallbackSource(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	csvURL := "https://sqs.example/wecredit-csv-whatsapp"
	config.Configs.AwsWeCreditCsvWhatsappQueueUrl = csvURL
	config.Configs.AwsWeCreditWhatsappQueueUrl = "https://sqs.example/wecredit-whatsapp"

	if !services.QueueLaneRejectsCsvFallbackSource(csvURL, "marketing") {
		t.Fatal("marketing Source on CSV queue must be rejected")
	}
	if !services.QueueLaneRejectsCsvFallbackSource(csvURL, "") {
		t.Fatal("blank Source on CSV queue must be rejected")
	}
	if services.QueueLaneRejectsCsvFallbackSource(csvURL, "csvfallback") {
		t.Fatal("csvfallback Source on CSV queue must be accepted")
	}
	if services.QueueLaneRejectsCsvFallbackSource("https://sqs.example/wecredit-whatsapp", "marketing") {
		t.Fatal("non-CSV queue must not enforce csvfallback Source")
	}
}

func TestQueueClientMismatchDoesNotStampPayloadClientClaim(t *testing.T) {
	// Blank Client scopes to wecredit — writing Redis on mismatch would poison
	// the real WeCredit claim for the same marketing Id.
	write, key := services.QueueClientMismatchRedisActionForTest(sdkModels.CommApiRequestBody{
		Client:  "",
		Channel: "whatsapp",
		EventId: "marketing-42",
	})
	if write {
		t.Fatal("mismatch path must not write Redis for blank→wecredit payload client")
	}
	if key != "marketing-42_wecredit_whatsapp" {
		t.Fatalf("documented poison key = %q", key)
	}

	write, key = services.QueueClientMismatchRedisActionForTest(sdkModels.CommApiRequestBody{
		Client:  "wecredit",
		Channel: "whatsapp",
		EventId: "marketing-42",
	})
	if write {
		t.Fatal("mismatch path must not write Redis for WeCredit payload on Trustfin queue")
	}
	if key != "marketing-42_wecredit_whatsapp" {
		t.Fatalf("WeCredit poison key = %q", key)
	}
}

func TestValidateConsumerQueueURLsRejectsTrustfinCollisions(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	shared := "https://sqs.example/trustfin-wa"
	config.Configs = models.Config{
		AwsTrustfinWhatsappQueueUrl: shared,
		AwsWeCreditWhatsappQueueUrl: shared,
	}
	if err := services.ValidateConsumerQueueURLs(); err == nil {
		t.Fatal("accepted TrustFin URL equal to WeCredit WhatsApp URL")
	}

	config.Configs.AwsWeCreditWhatsappQueueUrl = "https://sqs.example/wecredit-wa"
	config.Configs.AwsZapCashQueueUrl = shared
	if err := services.ValidateConsumerQueueURLs(); err == nil {
		t.Fatal("accepted TrustFin URL equal to ZapCash shared URL")
	}
}

func TestTrustfinSMSQueueLaneAndCollisions(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	smsURL := "https://sqs.example/trustfin-sms"
	config.Configs = models.Config{
		AwsTrustfinSmsQueueUrl:      smsURL,
		AwsTrustfinWhatsappQueueUrl: "https://sqs.example/trustfin-wa",
		AwsWeCreditSmsQueueUrl:      "https://sqs.example/wecredit-sms",
	}
	if err := services.ValidateConsumerQueueURLs(); err != nil {
		t.Fatalf("rejected distinct Trustfin SMS URL: %v", err)
	}
	found := false
	for _, u := range services.ConsumerQueueURLs() {
		if u == smsURL {
			found = true
		}
	}
	if !found {
		t.Fatal("Trustfin SMS queue must be polled")
	}
	if !services.QueueLaneRejectsClient(smsURL, "wecredit") {
		t.Fatal("WeCredit payload on Trustfin SMS queue must be rejected")
	}
	if services.QueueLaneRejectsClient(smsURL, "trustfin") {
		t.Fatal("Trustfin payload on Trustfin SMS queue must be accepted")
	}

	for _, collide := range []func(){
		func() { config.Configs.AwsWeCreditSmsQueueUrl = smsURL },
		func() { config.Configs.AwsTrustfinWhatsappQueueUrl = smsURL },
		func() { config.Configs.AwsApiEngineTrustfinSmsQueueUrl = smsURL },
		func() { config.Configs.AwsZapCashQueueUrl = smsURL },
	} {
		config.Configs = models.Config{AwsTrustfinSmsQueueUrl: smsURL}
		collide()
		if err := services.ValidateConsumerQueueURLs(); err == nil {
			t.Fatalf("accepted Trustfin SMS URL colliding with another lane: %+v", config.Configs)
		}
	}
}

func TestQueueLaneRejectsTrustfinSMSPayload(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	smsURL := "https://sqs.example/trustfin-sms"
	config.Configs = models.Config{AwsTrustfinSmsQueueUrl: smsURL}
	if services.QueueLaneRejectsTrustfinSMSPayload(smsURL, " Marketing ", "sms") {
		t.Fatal("marketing SMS must be accepted on the Trustfin SMS queue")
	}
	for _, tc := range []struct{ source, channel string }{
		{"apiengine", "SMS"},
		{"", "SMS"},
		{"csvfallback", "SMS"},
		{"marketing", "WHATSAPP"},
		{"marketing", ""},
	} {
		if !services.QueueLaneRejectsTrustfinSMSPayload(smsURL, tc.source, tc.channel) {
			t.Fatalf("source=%q channel=%q must be rejected on the Trustfin SMS queue", tc.source, tc.channel)
		}
	}
	if services.QueueLaneRejectsTrustfinSMSPayload("https://sqs.example/wecredit-sms", "apiengine", "WHATSAPP") {
		t.Fatal("other queues must not use the Trustfin SMS payload rule")
	}
	config.Configs = models.Config{}
	if services.QueueLaneRejectsTrustfinSMSPayload(smsURL, "apiengine", "WHATSAPP") {
		t.Fatal("blank Trustfin SMS queue URL must not reject anything")
	}
}

func TestValidateTrustfinSMSTrackingTargetNilPool(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs = models.Config{}
	if err := services.ValidateTrustfinSMSTrackingTarget(); err != nil {
		t.Fatalf("blank Trustfin SMS queue must not require the pool: %v", err)
	}
	config.Configs.AwsTrustfinSmsQueueUrl = "https://sqs.example/trustfin-sms"
	if err := services.ValidateTrustfinSMSTrackingTarget(); err == nil {
		t.Fatal("Trustfin SMS queue without TrustFin Marketing pool must refuse startup")
	}
}

func TestValidateConsumerQueueURLsRejectsSharedEqualsChannel(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	shared := "https://sqs.example/zapcash-shared"
	config.Configs = models.Config{
		AwsZapCashQueueUrl:         shared,
		AwsZapCashWhatsappQueueUrl: shared,
	}
	if err := services.ValidateConsumerQueueURLs(); err == nil {
		t.Fatal("accepted AWS_ZAPCASH_QUEUE_URL equal to AWS_ZAPCASH_WHATSAPP_QUEUE_URL")
	}

	config.Configs.AwsZapCashWhatsappQueueUrl = "https://sqs.example/zapcash-wa"
	config.Configs.AwsZapCashRcsQueueUrl = shared
	if err := services.ValidateConsumerQueueURLs(); err == nil {
		t.Fatal("accepted AWS_ZAPCASH_QUEUE_URL equal to AWS_ZAPCASH_RCS_QUEUE_URL")
	}

	config.Configs.AwsZapCashRcsQueueUrl = "https://sqs.example/zapcash-rcs"
	config.Configs.AwsTrustfinWhatsappQueueUrl = shared
	if err := services.ValidateConsumerQueueURLs(); err == nil {
		t.Fatal("accepted AWS_TRUSTFIN_WHATSAPP_QUEUE_URL equal to AWS_ZAPCASH_QUEUE_URL")
	}

	config.Configs.AwsTrustfinWhatsappQueueUrl = "https://sqs.example/trustfin-wa"
	if err := services.ValidateConsumerQueueURLs(); err != nil {
		t.Fatalf("rejected distinct shared vs channel URLs: %v", err)
	}
}

func TestMessageWrapperRetainsItsSourceQueue(t *testing.T) {
	legacyQueue := "https://sqs.example/legacy"
	zapCashQueue := "https://sqs.example/zapcash"

	// A client's shared worker pool can receive work from both queues. Queue
	// identity must travel with each message rather than being captured when
	// the pool's first worker starts.
	work := []services.MessageWrapper{
		{QueueURL: legacyQueue},
		{QueueURL: zapCashQueue},
	}

	if work[0].QueueURL != legacyQueue {
		t.Fatalf("legacy work queue = %q, want %q", work[0].QueueURL, legacyQueue)
	}
	if work[1].QueueURL != zapCashQueue {
		t.Fatalf("ZapCash work queue = %q, want %q", work[1].QueueURL, zapCashQueue)
	}
}

type queueAttributesStub struct {
	output *sqs.GetQueueAttributesOutput
	err    error
}

func (s queueAttributesStub) GetQueueAttributes(*sqs.GetQueueAttributesInput) (*sqs.GetQueueAttributesOutput, error) {
	return s.output, s.err
}

func TestParseRedriveMaxReceiveCount(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int
	}{
		{
			name: "string maxReceiveCount",
			raw:  `{"deadLetterTargetArn":"arn:aws:sqs:ap-south-1:123:wp-dlq","maxReceiveCount":"5"}`,
			want: 5,
		},
		{
			name: "numeric maxReceiveCount",
			raw:  `{"deadLetterTargetArn":"arn:aws:sqs:ap-south-1:123:wp-dlq","maxReceiveCount":5}`,
			want: 5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := services.ParseRedriveMaxReceiveCount(tc.raw)
			if err != nil || got != tc.want {
				t.Fatalf("got = %d, %v want %d", got, err, tc.want)
			}
		})
	}

	for _, raw := range []string{
		``,
		`not-json`,
		`{"maxReceiveCount":"5"}`,
		`{"deadLetterTargetArn":"arn:dlq","maxReceiveCount":"0"}`,
		`{"deadLetterTargetArn":"arn:dlq","maxReceiveCount":0}`,
		`{"deadLetterTargetArn":"arn:dlq","maxReceiveCount":"invalid"}`,
	} {
		if _, err := services.ParseRedriveMaxReceiveCount(raw); err == nil {
			t.Fatalf("accepted invalid policy %q", raw)
		}
	}
}

func TestLoadWhatsappRedriveMaxReceiveCount(t *testing.T) {
	policy := `{"deadLetterTargetArn":"arn:aws:sqs:ap-south-1:123:wp-dlq","maxReceiveCount":"3"}`
	stub := queueAttributesStub{output: &sqs.GetQueueAttributesOutput{
		Attributes: map[string]*string{"RedrivePolicy": aws.String(policy)},
	}}
	if got, err := services.LoadWhatsappRedriveMaxReceiveCount(stub, "https://sqs.example/wp"); err != nil || got != 3 {
		t.Fatalf("lookup = %d, %v", got, err)
	}
	if _, err := services.LoadWhatsappRedriveMaxReceiveCount(queueAttributesStub{err: errors.New("denied")}, "https://sqs.example/wp"); err == nil {
		t.Fatal("accepted AWS lookup failure")
	}
	if _, err := services.LoadWhatsappRedriveMaxReceiveCount(queueAttributesStub{}, "https://sqs.example/wp"); err == nil {
		t.Fatal("accepted missing attributes")
	}
}

func TestPrepareConsumerQueuesInvalidWhatsappPolicyIsIsolated(t *testing.T) {
	urls := []string{
		"https://sqs.example/wecredit-sms",
		"https://sqs.example/wecredit-whatsapp",
		"https://sqs.example/zapcash",
	}
	runtimes := services.PrepareConsumerQueues(queueAttributesStub{}, urls, urls[1])
	if len(runtimes) != 2 {
		t.Fatalf("enabled runtime count = %d, want 2", len(runtimes))
	}
	if runtimes[0].URL != urls[0] || runtimes[1].URL != urls[2] {
		t.Fatalf("invalid WhatsApp policy affected other queues: %#v", runtimes)
	}
}

func TestPrepareConsumerQueuesLoadsCsvLaneRedrive(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs.AwsZapCashCsvIvrQueueUrl = "https://sqs.example/zapcash-csv-ivr"
	config.Configs.AwsWeCreditCsvSmsQueueUrl = "https://sqs.example/wecredit-csv-sms"
	urls := []string{config.Configs.AwsZapCashCsvIvrQueueUrl, config.Configs.AwsWeCreditCsvSmsQueueUrl}

	policy := `{"deadLetterTargetArn":"arn:aws:sqs:ap-south-1:123:csv-dlq","maxReceiveCount":"5"}`
	stub := queueAttributesStub{output: &sqs.GetQueueAttributesOutput{
		Attributes: map[string]*string{"RedrivePolicy": aws.String(policy)},
	}}
	runtimes := services.PrepareConsumerQueues(stub, urls, "")
	if len(runtimes) != 2 || runtimes[0].RedriveMaxReceiveCount != 5 || runtimes[1].RedriveMaxReceiveCount != 5 {
		t.Fatalf("CSV lane runtimes = %#v, want maxReceiveCount 5 from the queue policy", runtimes)
	}

	runtimes = services.PrepareConsumerQueues(queueAttributesStub{err: errors.New("denied")}, urls, "")
	if len(runtimes) != 2 || runtimes[0].RedriveMaxReceiveCount != 10 {
		t.Fatalf("CSV lane runtimes = %#v, want consume kept with default 10", runtimes)
	}
}

func TestZapCashDirectInputAuditTableLeavesHandlerChannelsAlone(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs.SdkSmsInputTable = "SmsInputAuditTable"
	config.Configs.SdkEmailInputTable = "EmailInputAuditTable"
	config.Configs.SdkWhatsappInputTable = "WhatsappInputAuditTable"
	config.Configs.SdkRcsInputTable = "RcsInputAuditTable"

	if got := services.ZapCashDirectInputAuditTable(variables.SMS); got != "SmsInputAuditTable" {
		t.Fatalf("SMS input table = %q", got)
	}
	if got := services.ZapCashDirectInputAuditTable(variables.Email); got != "EmailInputAuditTable" {
		t.Fatalf("email input table = %q", got)
	}
	if got := services.ZapCashDirectInputAuditTable(variables.WhatsApp); got != "" {
		t.Fatalf("WhatsApp input table = %q, want handler-owned", got)
	}
	if got := services.ZapCashDirectInputAuditTable(variables.RCS); got != "" {
		t.Fatalf("RCS input table = %q, want handler-owned", got)
	}
}

func TestShouldForceAckSealedZapCash(t *testing.T) {
	msg := &sqs.Message{Attributes: map[string]*string{
		"ApproximateReceiveCount": aws.String("9"),
	}}
	if !services.ShouldForceAckSealedZapCash(msg, 10) {
		t.Fatal("receiveCount 9 of 10 must force-ACK")
	}
	if services.ShouldForceAckSealedZapCash(msg, 11) {
		t.Fatal("receiveCount 9 of 11 must still hold")
	}
	msg.Attributes["ApproximateReceiveCount"] = aws.String("1")
	if services.ShouldForceAckSealedZapCash(msg, 10) {
		t.Fatal("early receives must not force-ACK")
	}
}

func TestLenderEventClaimAppliesToPushOnEveryQueue(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs.AwsZapCashQueueUrl = "https://sqs.example/zapcash"
	config.Configs.AwsZapCashWhatsappQueueUrl = "https://sqs.example/zapcash-wa"

	pushMsg := sdkModels.CommApiRequestBody{Channel: variables.PUSH}
	whatsapp := sdkModels.CommApiRequestBody{Channel: variables.WhatsApp}
	if !services.LenderEventClaimApplies(pushMsg, "https://sqs.example/other") {
		t.Fatal("PUSH on a non-direct queue must claim EventId")
	}
	if services.LenderEventClaimApplies(whatsapp, "https://sqs.example/other") {
		t.Fatal("WhatsApp on the shared queue must stay on sdk.Send")
	}
	if !services.LenderEventClaimApplies(whatsapp, "https://sqs.example/zapcash") {
		t.Fatal("WhatsApp on the ZapCash queue must claim EventId")
	}
	if !services.LenderEventClaimApplies(whatsapp, "https://sqs.example/zapcash-wa") {
		t.Fatal("WhatsApp on the dedicated ZapCash WA queue must claim EventId")
	}
	marketing := sdkModels.CommApiRequestBody{Channel: variables.WhatsApp, Source: "marketing", SourceRowId: 9}
	if services.LenderEventClaimApplies(marketing, "https://sqs.example/zapcash") {
		t.Fatal("marketing WhatsApp keeps its own claim")
	}
	if !services.PushRedeliveryWaits(variables.PUSH, "", "") {
		t.Fatal("a live PUSH claim must keep the SQS message")
	}
	if services.PushRedeliveryWaits(variables.PUSH, "fcm-1", "") || services.PushRedeliveryWaits(variables.WhatsApp, "", "") {
		t.Fatal("a sealed PUSH claim and other channels are not an in-flight wait")
	}
}

func TestZapCashPushClaimSealStopsBlankRedelivery(t *testing.T) {
	txn, errMsg := services.ZapCashPushClaimSeal(push.Result{
		AckSQS:    true,
		Submitted: 1,
		OutputAudits: []map[string]interface{}{
			{"ProviderMessageId": " fcm-1 "},
		},
	})
	if txn != "fcm-1" || errMsg != "" {
		t.Fatalf("submitted seal = %q %q", txn, errMsg)
	}
	if services.ZapCashBlankClaimShouldReclaim(txn, errMsg, 2) {
		t.Fatal("a submitted PUSH claim must not be reclaimed")
	}

	txn, errMsg = services.ZapCashPushClaimSeal(push.Result{AckSQS: true, Skipped: 2})
	if txn != "" || errMsg == "" {
		t.Fatalf("skipped seal = %q %q", txn, errMsg)
	}
	if services.ZapCashBlankClaimShouldReclaim(txn, errMsg, 2) {
		t.Fatal("a terminal PUSH skip must not be reclaimed")
	}

	txn, errMsg = services.ZapCashPushClaimSeal(push.Result{AckSQS: false, Submitted: 1})
	if txn != "" || errMsg != "" {
		t.Fatalf("unfinished seal = %q %q, want empty", txn, errMsg)
	}
}

func TestCsvFallbackPushOutputSummarizesDevices(t *testing.T) {
	sent := services.CsvFallbackPushOutput(push.Result{AckSQS: true, Submitted: 1, FailedFinal: 1}, "fcm-1", "")
	if sent["IsSent"] != true || sent["TransactionId"] != "fcm-1" {
		t.Fatalf("partial send = %+v", sent)
	}
	failed := services.CsvFallbackPushOutput(push.Result{
		AckSQS:       true,
		FailedFinal:  1,
		OutputAudits: []map[string]interface{}{{"ErrorCode": " UNREGISTERED "}},
	}, "", "push failed")
	if failed["IsSent"] != false || failed["ResponseMessage"] != "UNREGISTERED" {
		t.Fatalf("failed = %+v", failed)
	}
	blank := services.CsvFallbackPushOutput(push.Result{AckSQS: true}, "", "")
	if blank["ResponseMessage"] == "" {
		t.Fatalf("a terminal row needs a reason: %+v", blank)
	}
}

func TestPushFinishedAttemptDeletesLikeOtherChannels(t *testing.T) {
	if !services.PushAttemptDeletesSQS(push.Result{AckSQS: true, Submitted: 1}) {
		t.Fatal("a finished PUSH attempt must delete the SQS message")
	}
	if !services.PushAttemptDeletesSQS(push.Result{AckSQS: true, FailedFinal: 1}) {
		t.Fatal("a terminal PUSH failure must delete the SQS message")
	}
	if services.PushAttemptDeletesSQS(push.Result{AckSQS: false, Submitted: 1}) {
		t.Fatal("an unfinished PUSH batch must stay for retry")
	}
	if services.PushAttemptDeletesSQS(push.Result{AckSQS: true, Superseded: true}) {
		t.Fatal("a superseded PUSH delivery must leave the owner's message")
	}
}

func TestZapCashBlankClaimShouldReclaim(t *testing.T) {
	if services.ZapCashBlankClaimShouldReclaim("", "", 1) {
		t.Fatal("first receive must keep a blank in-flight claim")
	}
	if !services.ZapCashBlankClaimShouldReclaim("", "", 2) {
		t.Fatal("redelivery must reclaim a blank claim")
	}
	if services.ZapCashBlankClaimShouldReclaim("txn-1", "", 2) || services.ZapCashBlankClaimShouldReclaim("", "vendor off", 2) {
		t.Fatal("a recorded outcome must stay")
	}
	if !services.ShouldReclaimBlankZapCashClaim(variables.IVR, "", "", 2) || !services.ShouldReclaimBlankZapCashClaim(variables.RCS, "", "", 2) || !services.ShouldReclaimBlankZapCashClaim(variables.WhatsApp, "", "", 2) {
		t.Fatal("IVR, RCS, and WhatsApp redelivery must reclaim a blank claim")
	}
	if services.ShouldReclaimBlankZapCashClaim(variables.IVR, "", "ivr_attempted", 2) {
		t.Fatal("a stamped IVR claim must stay")
	}
	if !services.ZapCashIvrClaimInFlight(variables.IVR, "", "ivr_attempted") {
		t.Fatal("ivr_attempted must be treated as in-flight")
	}
	if services.ZapCashIvrClaimInFlight(variables.IVR, "txn-1", "") || services.ZapCashIvrClaimInFlight(variables.IVR, "", "ivr_accepted") || services.ZapCashIvrClaimInFlight(variables.RCS, "", "ivr_attempted") {
		t.Fatal("sealed or non-IVR claims are not in-flight")
	}
}
