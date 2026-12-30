package ivr

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	pinnacleIvr "github.com/wecredit/communication-sdk/internal/channels/ivr/pinnacle"
	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/internal/persistence"
	"github.com/wecredit/communication-sdk/internal/ratelimit"
	"github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

const (
	markerAttempted = "ivr_attempted"
	markerAccepted  = "ivr_accepted"
	markerRejected  = "ivr_provider_rejected"
	markerUnknown   = "ivr_outcome_unknown"
	markerNotSent   = "ivr_not_sent"
)

var (
	voiceIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)
	msisdnPattern  = regexp.MustCompile(`^[0-9]{10}$`)

	stampClaimFn = func(hash, field, marker string) (int, error) {
		return redis.StampIvrClaimIfBlank(redis.RDB, hash, field, marker)
	}
	setOutcomeFn = func(hash, field, transactionID, category string) error {
		return redis.SetIvrClaimOutcome(redis.RDB, hash, field, transactionID, category)
	}
	reclaimBlankFn = func(hash, field string) (bool, error) {
		return redis.ReclaimBlankMobileChannelKey(redis.RDB, hash, field)
	}
)

// SetClaimHooksForTest replaces the Redis claim calls for one test.
func SetClaimHooksForTest(
	stamp func(hash, field, marker string) (int, error),
	outcome func(hash, field, transactionID, category string) error,
	reclaim func(hash, field string) (bool, error),
) func() {
	previousStamp, previousOutcome, previousReclaim := stampClaimFn, setOutcomeFn, reclaimBlankFn
	if stamp != nil {
		stampClaimFn = stamp
	}

	if outcome != nil {
		setOutcomeFn = outcome
	}

	if reclaim != nil {
		reclaimBlankFn = reclaim
	}

	return func() {
		stampClaimFn, setOutcomeFn, reclaimBlankFn = previousStamp, previousOutcome, previousReclaim
	}
}

// AttemptResult tells the consumer whether the SQS receipt should be deleted.
// DeleteMessage false leaves the message until visibility ends.
// DeferredPersist means Core Input/Output were not written locally; the consumer
// must EnqueueDurably before ACK when async writers are on.
type AttemptResult struct {
	DeleteMessage   bool
	InactiveVendor  bool
	Accepted        bool
	DeferredPersist bool
	InputAudit      map[string]interface{}
	OutputAudit     map[string]interface{}
	AlreadyMarked   bool
}

// SendAttempt places at most one Pinnacle call for an established stamp.
func SendAttempt(ctx context.Context, data *sdkModels.CommApiRequestBody, inputAudit map[string]interface{}) AttemptResult {
	return sendAttempt(ctx, data, inputAudit, false)
}

// SendAttemptWithoutCoreAudits is SendAttempt for callers that persist their own
// audit (CSV fallback). It never writes Core IVR tables. New outcomes return
// audit maps with DeferredPersist set; AlreadyMarked tells the caller to replay.
func SendAttemptWithoutCoreAudits(ctx context.Context, data *sdkModels.CommApiRequestBody, inputAudit map[string]interface{}) AttemptResult {
	return sendAttempt(ctx, data, inputAudit, true)
}

func sendAttempt(ctx context.Context, data *sdkModels.CommApiRequestBody, inputAudit map[string]interface{}, callerOwnsAudits bool) AttemptResult {
	if data == nil {
		return AttemptResult{DeleteMessage: true}
	}

	if !channelHelper.IsVendorActive(data.Client, data.Vendor, data.Channel) {
		return AttemptResult{InactiveVendor: true}
	}

	voiceID, templateName, reject := resolveSend(*data)
	if reject != "" {
		return finishNotSent(*data, inputAudit, templateName, reject, callerOwnsAudits)
	}

	pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor)
	if pause.HoldQueue() {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold IVR client=%s channel=%s vendor=%s commId=%s reason=%s",
			data.Client, data.Channel, data.Vendor, data.CommId, pause.Reason,
		))
		return AttemptResult{DeleteMessage: false}
	}

	if !channelHelper.ShouldHitVendorForSend(data.Client, data.Channel, data.Vendor) {
		return finishNotSent(*data, inputAudit, templateName, "should_hit_vendor_off", callerOwnsAudits)
	}

	if decision := channelHelper.EvaluateZapCashSendCutoff(data.Client); !decision.Allowed() {
		return finishNotSent(*data, inputAudit, templateName, decision.Code, callerOwnsAudits)
	}

	if ctx.Err() != nil {
		return cancelBeforeStamp(*data)
	}

	if err := ratelimit.WaitFor(ctx, ratelimit.KeyWithChannel(variables.PINNACLE, data.Client, "ivr")); err != nil || ctx.Err() != nil {
		return cancelBeforeStamp(*data)
	}

	// Re-check after WaitFor so a 19:59 admit cannot dial past the IST hour.
	if decision := channelHelper.EvaluateZapCashSendCutoff(data.Client); !decision.Allowed() {
		return finishNotSent(*data, inputAudit, templateName, decision.Code, callerOwnsAudits)
	}

	redisKey := channelHelper.GenerateRedisKeyForRequest(*data)
	stamp, stampErr := stampClaimFn(config.Configs.CommIdempotentKey, redisKey, markerAttempted)
	if stampErr != nil {
		utils.Error(fmt.Errorf("ivr_attempt_stamp_ambiguous commId=%s", data.CommId))
		return AttemptResult{}
	}

	switch stamp {
	case 1:
	case 0:
		utils.Info(fmt.Sprintf("ivr_attempt_already_marked commId=%s", data.CommId))
		return AttemptResult{AlreadyMarked: true, DeleteMessage: !callerOwnsAudits && !deferZapCashCoreAudits(data.Client, data.Channel)}
	default:
		utils.Error(fmt.Errorf("ivr_attempt_stamp_failed commId=%s", data.CommId))
		return AttemptResult{}
	}

	if ctx.Err() != nil {
		recordOutcome(*data, "", markerUnknown)
		return finalizeAudits(*data, inputAudit, templateName, false, pinnacleIvr.PrefixUnknown+" cancelled", "", "", callerOwnsAudits)
	}

	result, callErr := pinnacleIvr.PostSingleCall(ctx, config.Configs.PinnacleZapcashIvrApiUrl, pinnacleIvr.CallRequest{
		UserName:   config.Configs.PinnacleZapcashIvrApiUsername,
		Password:   config.Configs.PinnacleZapcashIvrApiPassword,
		VoiceId:    voiceID,
		MSISDN:     strings.TrimSpace(data.Mobile),
		CustCallID: data.CommId,
		OBDType:    "SINGLE_VOICE",
	})

	if callErr != nil && result.RedisCategory == "" {
		result.RedisCategory = markerUnknown
		result.ResponseMessage = pinnacleIvr.PrefixUnknown
	}

	if result.IsSent {
		if result.TransactionID != "" {
			recordOutcome(*data, result.TransactionID, "")
		} else {
			recordOutcome(*data, "", markerAccepted)
		}

		utils.Info(fmt.Sprintf(
			"provider_accepted commId=%s client=%s http=%d errCode=%s txn=%s",
			data.CommId, data.Client, result.HTTPStatus, result.ErrCode, result.TransactionID,
		))
		// Verbose vendor dumps kept off INFO (WEC-117). Uncomment for Pinnacle debug only.
		// utils.Info(fmt.Sprintf(
		// 	"provider_accepted commId=%s client=%s http=%d errCode=%s txn=%s apiRequest=%s apiCurl=%s apiResponse=%s",
		// 	data.CommId, data.Client, result.HTTPStatus, result.ErrCode, result.TransactionID,
		// 	result.RequestJSON, result.ApiCurl, result.RawBody,
		// ))
	} else {
		category := result.RedisCategory
		if category == "" {
			category = markerUnknown
		}

		recordOutcome(*data, "", category)
		logCategory := "provider_outcome_unknown"
		if category == markerRejected {
			logCategory = "provider_rejected"
		}

		utils.Info(fmt.Sprintf(
			"%s commId=%s client=%s http=%d errCode=%s errDesc=%q txn=%s camp=%s bodyLen=%d bodyFp=%s callErr=%v",
			logCategory, data.CommId, data.Client, result.HTTPStatus,
			result.ErrCode, result.ErrDesc, result.TransactionID, result.CampaignID,
			result.BodyLen, result.BodyFP, callErr,
		))
		// Exact response body + redacted request curl (Password=***). Commented — too noisy/PII-heavy for prod INFO (WEC-117).
		// utils.Info(fmt.Sprintf(
		// 	"%s commId=%s client=%s http=%d errCode=%s errDesc=%q txn=%s camp=%s bodyLen=%d bodyFp=%s callErr=%v apiRequest=%s apiCurl=%s apiResponse=%s",
		// 	logCategory, data.CommId, data.Client, result.HTTPStatus,
		// 	result.ErrCode, result.ErrDesc, result.TransactionID, result.CampaignID,
		// 	result.BodyLen, result.BodyFP, callErr, result.RequestJSON, result.ApiCurl, result.RawBody,
		// ))
	}

	return finalizeAudits(*data, inputAudit, templateName, result.IsSent, result.ResponseMessage, result.TransactionID, result.CampaignID, callerOwnsAudits)
}

func resolveSend(data sdkModels.CommApiRequestBody) (voiceID, templateName, reject string) {
	if !strings.EqualFold(strings.TrimSpace(data.Vendor), variables.PINNACLE) {
		return "", "", "vendor"
	}

	if strings.TrimSpace(config.Configs.PinnacleZapcashIvrApiUrl) == "" ||
		strings.TrimSpace(config.Configs.PinnacleZapcashIvrApiUsername) == "" ||
		strings.TrimSpace(config.Configs.PinnacleZapcashIvrApiPassword) == "" ||
		strings.Contains(config.Configs.PinnacleZapcashIvrApiUrl, "@") {
		return "", "", "config"
	}

	if !msisdnPattern.MatchString(strings.TrimSpace(data.Mobile)) {
		return "", "", "msisdn"
	}

	templateDetails, found := cache.GetCache().GetMappedData(cache.TemplateDetailsData)
	if !found {
		return "", "", "template"
	}

	templateData, _, err := channelHelper.ResolveTemplateData(data, templateDetails)
	if err != nil {
		return "", "", "template"
	}

	name, _ := templateData["TemplateName"].(string)
	voice, _ := templateData["VoiceId"].(string)
	voice = strings.TrimSpace(voice)
	if !voiceIDPattern.MatchString(voice) {
		return "", strings.TrimSpace(name), "voice_id"
	}

	return voice, strings.TrimSpace(name), ""
}

func finishNotSent(data sdkModels.CommApiRequestBody, inputAudit map[string]interface{}, templateName, category string, callerOwnsAudits bool) AttemptResult {
	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	if _, err := stampClaimFn(config.Configs.CommIdempotentKey, redisKey, markerNotSent); err != nil {
		utils.Error(fmt.Errorf("ivr_attempt_stamp_ambiguous commId=%s category=%s", data.CommId, category))
	}

	utils.Info(fmt.Sprintf("ivr_not_sent commId=%s category=%s", data.CommId, category))
	return finalizeAudits(data, inputAudit, templateName, false, pinnacleIvr.PrefixNotSent+" "+category, "", "", callerOwnsAudits)
}

func cancelBeforeStamp(data sdkModels.CommApiRequestBody) AttemptResult {
	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	if _, err := reclaimBlankFn(config.Configs.CommIdempotentKey, redisKey); err != nil {
		utils.Error(fmt.Errorf("ivr_rate_limit_release_failed commId=%s", data.CommId))
		return AttemptResult{}
	}

	utils.Info(fmt.Sprintf("ivr_rate_limit_cancelled commId=%s", data.CommId))
	return AttemptResult{}
}

func recordOutcome(data sdkModels.CommApiRequestBody, transactionID, category string) {
	redisKey := channelHelper.GenerateRedisKeyForRequest(data)
	if err := setOutcomeFn(config.Configs.CommIdempotentKey, redisKey, transactionID, category); err != nil {
		utils.Error(fmt.Errorf("ivr_outcome_update_failed commId=%s category=%s", data.CommId, category))
	}
}

func deferZapCashCoreAudits(client, channel string) bool {
	return persistence.AsyncEnabled(client, channel) && persistence.WriterActive(client, channel)
}

func finalizeAudits(data sdkModels.CommApiRequestBody, inputAudit map[string]interface{}, templateName string, isSent bool, responseMessage, transactionID, campaignID string, callerOwnsAudits bool) AttemptResult {
	input, output := buildAuditMaps(data, inputAudit, templateName, isSent, responseMessage, transactionID, campaignID)
	if callerOwnsAudits || deferZapCashCoreAudits(data.Client, data.Channel) {
		// Terminal not-sent / provider rejects must still ACK SQS even when the
		// async Core stream is paused — otherwise overnight reclaim redials.
		// Accepted dials keep hold-ACK until enqueue succeeds (repair on sealed redelivery).
		return AttemptResult{
			Accepted:        isSent,
			DeferredPersist: true,
			DeleteMessage:   !isSent,
			InputAudit:      input,
			OutputAudit:     output,
		}
	}

	inputErr, outputErr := writeAuditsSync(data, input, output)
	if database.HoldSQSAckAfterAcceptedAudits(isSent, inputErr, outputErr) {
		utils.Error(fmt.Errorf(
			"holding SQS ack after accepted IVR send: commId=%s input_audit=%v output_audit=%v",
			data.CommId, inputErr, outputErr,
		))

		return AttemptResult{Accepted: isSent, InputAudit: input, OutputAudit: output}
	}

	return AttemptResult{DeleteMessage: true, Accepted: isSent, InputAudit: input, OutputAudit: output}
}

func buildAuditMaps(data sdkModels.CommApiRequestBody, inputAudit map[string]interface{}, templateName string, isSent bool, responseMessage, transactionID, campaignID string) (input, output map[string]interface{}) {
	if inputAudit == nil {
		input = map[string]interface{}{}
	} else {
		input = map[string]interface{}{}
		for key, value := range inputAudit {
			input[key] = value
		}
	}

	input["CommId"] = data.CommId

	output = map[string]interface{}{
		"CommId":          data.CommId,
		"TemplateName":    templateName,
		"TransactionId":   transactionID,
		"Vendor":          data.Vendor,
		"IsSent":          isSent,
		"ResponseMessage": responseMessage,
		"MobileNumber":    data.Mobile,
	}
	if campaignID != "" {
		output["CampaignId"] = campaignID
	}

	return input, output
}

func writeAuditsSync(data sdkModels.CommApiRequestBody, input, output map[string]interface{}) (inputErr, outputErr error) {
	logAuditEnqueue(data.CommId, config.Configs.SdkIvrInputTable)
	inputErr = channelHelper.PersistZapCashAuditIfNeeded(data, config.Configs.SdkIvrInputTable, redis.AuditSideInput, input)
	logAuditEnqueue(data.CommId, config.Configs.IvrOutputTable)
	outputErr = channelHelper.PersistZapCashAuditIfNeeded(data, config.Configs.IvrOutputTable, redis.AuditSideOutput, output)
	return inputErr, outputErr
}

func logAuditEnqueue(commID, table string) {
	utils.Info(fmt.Sprintf("ivr_audit_enqueue commId=%s table=%s", commID, table))
}
