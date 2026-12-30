package services

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/internal/channels/ivr"
	"github.com/wecredit/communication-sdk/internal/channels/push"
	"github.com/wecredit/communication-sdk/internal/channels/rcs"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/internal/metrics"
	"github.com/wecredit/communication-sdk/internal/models/redisModels"
	"github.com/wecredit/communication-sdk/internal/persistence"
	"github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	sdkServices "github.com/wecredit/communication-sdk/sdk/services"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

const (
	csvFallbackInactiveVendor = "requested vendor is not active"
	csvFallbackAttempted      = "csv_provider_attempted"
)

func stampCsvFallbackAttempt(data sdkModels.CommApiRequestBody) error {
	field := channelHelper.GenerateRedisKeyForRequest(data)
	stamped, err := redis.StampClaimIfBlank(redis.RDB, config.Configs.CommIdempotentKey, field, csvFallbackAttempted)
	if err != nil {
		return err
	}
	if stamped != 1 {
		return fmt.Errorf("CSV fallback attempt claim is no longer blank")
	}
	return nil
}

func csvFallbackClaimInFlight(txn, reason string) bool {
	return marketingRedisClaimBlank(txn, reason) || reason == csvFallbackAttempted
}

func releaseRetryableCsvFallbackAttempt(data sdkModels.CommApiRequestBody) {
	field := channelHelper.GenerateRedisKeyForRequest(data)
	_, err := redis.ReleaseStampedClaim(redis.RDB, config.Configs.CommIdempotentKey, field, csvFallbackAttempted)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback retryable attempt release failed: %v", data.Client, data.EventId, err))
	}
}

// resolveCsvFallbackLane picks the lane from payload Client+Channel, then from the queue.
func resolveCsvFallbackLane(data sdkModels.CommApiRequestBody, queueURL, channel string) (csvfallback.Lane, bool) {
	lane, ok := csvfallback.LaneFromPayload(data.Client, data.Channel)
	if !ok {
		lane, ok = csvfallback.LaneFromQueueURL(queueURL)
	}
	if !ok || !strings.EqualFold(lane.Channel, channel) {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback %s lane unresolved", data.Client, data.EventId, strings.ToLower(channel)))
		return csvfallback.Lane{}, false
	}
	if !csvFallbackAsyncActive(lane) && database.DBtechWrite == nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback refused: communication MySQL unavailable", data.Client, data.EventId))
		return csvfallback.Lane{}, false
	}
	return lane, true
}

// claimCsvFallbackSend claims the CSV EventId plus the campaign day-cap key.
// A blank claim on a redelivery is past the visibility timeout, so the earlier
// attempt finished or died before sealing; release it and claim again.
func claimCsvFallbackSend(data sdkModels.CommApiRequestBody, msg *sqs.Message) (skipSend, campaignDuplicate bool, redisTxn, redisErr string, err error) {
	skipSend, campaignDuplicate, redisTxn, redisErr, err = claimOrSkipMarketingDispatch(data)
	if err == nil && skipSend && marketingRedisClaimBlank(redisTxn, redisErr) && approximateReceiveCount(msg) > 1 {
		field := channelHelper.GenerateRedisKeyForRequest(data)
		reclaimed, reclaimErr := redis.ReclaimBlankMobileChannelKey(redis.RDB, config.Configs.CommIdempotentKey, field)
		if reclaimErr != nil {
			return false, false, "", "", reclaimErr
		}
		if reclaimed {
			skipSend, campaignDuplicate, redisTxn, redisErr, err = claimOrSkipMarketingDispatch(data)
		}
	}
	return gateZapCashCsvOnNurture(data, skipSend, campaignDuplicate, redisTxn, redisErr, err)
}

// claimCsvFallbackWhatsapp is the WhatsApp claim; the WA handler owns blank-claim reclaim.
func claimCsvFallbackWhatsapp(data sdkModels.CommApiRequestBody) (skipSend, campaignDuplicate bool, redisTxn, redisErr string, err error) {
	skipSend, campaignDuplicate, redisTxn, redisErr, err = claimOrSkipMarketingDispatch(data)
	return gateZapCashCsvOnNurture(data, skipSend, campaignDuplicate, redisTxn, redisErr, err)
}

// gateZapCashCsvOnNurture seals a fresh ZapCash CSV claim as a duplicate when
// nurture already claimed the same loan, stage, channel, date and slot. The
// sealed claim replays as a terminal skip, so no vendor is hit.
func gateZapCashCsvOnNurture(data sdkModels.CommApiRequestBody, skipSend, campaignDuplicate bool, redisTxn, redisErr string, err error) (bool, bool, string, string, error) {
	if err != nil || skipSend || campaignDuplicate {
		return skipSend, campaignDuplicate, redisTxn, redisErr, err
	}
	claimed, checkErr := zapCashNurtureClaimed(data)
	if checkErr != nil {
		releaseMarketingDispatchClaims(data)
		return false, false, "", "", fmt.Errorf("zapcash nurture claim check: %w", checkErr)
	}
	if !claimed {
		return false, false, "", "", nil
	}
	if sealErr := channelHelper.UpdateRedisErrorMessage(data, channelHelper.ZapCashNurtureDuplicateMessage); sealErr != nil {
		releaseMarketingDispatchClaims(data)
		return false, false, "", "", sealErr
	}
	return true, false, "", channelHelper.ZapCashNurtureDuplicateMessage, nil
}

// GateZapCashCsvOnNurtureForTest exposes gateZapCashCsvOnNurture on a fresh claim.
func GateZapCashCsvOnNurtureForTest(data sdkModels.CommApiRequestBody) (skipSend bool, redisErr string, err error) {
	skipSend, _, _, redisErr, err = gateZapCashCsvOnNurture(data, false, false, "", "", nil)
	return skipSend, redisErr, err
}

// CsvFallbackForceAckForTest exposes csvFallbackForceAck.
func CsvFallbackForceAckForTest(laneID string, data sdkModels.CommApiRequestBody, msg *sqs.Message, redriveMaxReceiveCount int) bool {
	return csvFallbackForceAck(csvfallback.MustLane(laneID), data, msg, redriveMaxReceiveCount, "test")
}

// zapCashNurtureClaimed reports whether nurture's EventId field exists for this
// ZapCash row. Any value, including a blank in-flight claim, means nurture owns the send.
func zapCashNurtureClaimed(data sdkModels.CommApiRequestBody) (bool, error) {
	if !strings.EqualFold(strings.TrimSpace(data.Client), variables.ZapCash) {
		return false, nil
	}
	exists, _, _, err := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, channelHelper.ZapCashNurtureEventID(data), redis.RDB)
	if err != nil || exists || !strings.EqualFold(strings.TrimSpace(data.CollectionSlot), "slot-1") {
		return exists, err
	}

	// A default first-slot CSV also overlaps the legacy morning collection.
	data.CollectionSlot = "morning"
	exists, _, _, err = redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, channelHelper.ZapCashNurtureEventID(data), redis.RDB)
	return exists, err
}

// csvFallbackClaimSealed is true when the CSV claim holds a terminal result.
func csvFallbackClaimSealed(data sdkModels.CommApiRequestBody) bool {
	exists, txn, errMsg, err := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, channelHelper.GenerateRedisKeyForRequest(data), redis.RDB)
	return err == nil && exists && !csvFallbackClaimInFlight(txn, errMsg)
}

// csvFallbackForceAck allows deleting a sealed CSV message whose Tech audit
// keeps failing once it reaches maxReceiveCount−1, instead of sending it to the DLQ.
func csvFallbackForceAck(lane csvfallback.Lane, data sdkModels.CommApiRequestBody, msg *sqs.Message, redriveMaxReceiveCount int, reason string) bool {
	if !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) || !csvFallbackClaimSealed(data) {
		return false
	}
	utils.Warn(fmt.Sprintf(
		"[Client:%s EventId:%s Channel:%s] csvfallback %s force-ACK sealed near DLQ reason=%s receiveCount=%d maxReceiveCount=%d (Tech audit row missing)",
		data.Client, data.EventId, data.Channel, lane.ID, reason, approximateReceiveCount(msg), redriveMaxReceiveCount,
	))
	metrics.ValueByChannel("CsvFallbackForceAckNearDLQ", "Count", data.Client, data.Channel, 1)
	return true
}

// csvFallbackTerminalOutput rebuilds the audit output from a sealed Redis claim.
func csvFallbackTerminalOutput(redisTxn, redisErr string) map[string]interface{} {
	if txn := strings.TrimSpace(redisTxn); txn != "" {
		return map[string]interface{}{"IsSent": true, "TransactionId": txn}
	}
	return map[string]interface{}{"IsSent": false, "ResponseMessage": strings.TrimSpace(redisErr)}
}

// finishCsvFallback records the Tech audit, then deletes the SQS message.
// A failed audit write keeps the message so the sealed claim replays it, until
// maxReceiveCount−1, where a sealed send is acknowledged instead of DLQ'd.
func finishCsvFallback(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody, output map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	if err := writeCsvFallbackOutput(ctx, lane, data, output, nil); err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback %s audit failed: %v", data.Client, data.EventId, lane.ID, err))
		if !csvFallbackForceAck(lane, data, msg, redriveMaxReceiveCount, "audit_fail") {
			return false, false
		}
	}
	return deleteCsvFallback(ctx, lane, data, sqsClient, queueURL, msg)
}

// Use the known provider result without reading the unsealed Redis claim.
// The attempt stamp or PUSH device terminal notes protect against resends.
func finishCsvFallbackWithoutSeal(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody, output map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message) (bool, bool) {
	terminal := redisModels.MobileChannelRedisData{HitAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if err := writeCsvFallbackOutput(ctx, lane, data, output, &terminal); err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback %s audit after seal failure: %w", data.Client, data.EventId, lane.ID, err))
		return false, false
	}
	return deleteCsvFallback(ctx, lane, data, sqsClient, queueURL, msg)
}

// A durable append or SQL write can outlive a failed SQS delete or Redis seal.
func csvFallbackAuditRecorded(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody) (bool, error) {
	queued, queueErr := persistence.CsvFallbackAuditQueued(ctx, lane.AsyncChannel, data.EventId)
	if queued {
		return true, nil
	}
	if database.DBtechWrite == nil {
		return false, queueErr
	}
	recorded, err := database.CsvFallbackAuditExists(database.DBtechWrite.WithContext(ctx), lane.AuditTable(), data.EventId)
	if recorded || err != nil {
		return recorded, err
	}
	return false, queueErr
}

func replayStampedCsvFallback(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message) (bool, bool) {
	recorded, err := csvFallbackAuditRecorded(ctx, lane, data)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback %s audit lookup failed: %w", data.Client, data.EventId, lane.ID, err))
	}
	if !recorded {
		return false, false
	}
	return deleteCsvFallback(ctx, lane, data, sqsClient, queueURL, msg)
}

func deleteCsvFallback(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message) (bool, bool) {
	deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if !deleted {
		utils.Error(fmt.Errorf("failed to delete csvfallback %s message: %v", lane.ID, delErr))
	}
	return true, deleted
}

// rejectCsvFallback seals a terminal error so redelivery cannot send, then records it.
func rejectCsvFallback(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody, reason string, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	if err := channelHelper.UpdateRedisErrorMessage(data, reason); err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback failed to seal %q: %v", data.Client, data.EventId, reason, err))
		return false, false
	}
	return finishCsvFallback(ctx, lane, data, map[string]interface{}{"IsSent": false, "ResponseMessage": reason}, sqsClient, queueURL, msg, redriveMaxReceiveCount)
}

func csvFallbackSendPaused(data sdkModels.CommApiRequestBody) bool {
	pause := channelHelper.SendPauseDecision(data.Client, data.Channel, data.Vendor)
	if !pause.HoldQueue() && !pause.PausePoll {
		return false
	}
	utils.Warn(fmt.Sprintf("COMM_SEND_PAUSE hold csvfallback %s client=%s vendor=%s reason=%s", data.Channel, data.Client, data.Vendor, pause.Reason))
	return true
}

// replayCsvFallbackTerminal handles a redelivery whose claim is already sealed.
func replayCsvFallbackTerminal(ctx context.Context, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redisTxn, redisErr string, redriveMaxReceiveCount int) (bool, bool) {
	lane, ok := resolveCsvFallbackLane(data, queueURL, data.Channel)
	if !ok {
		return false, false
	}
	return finishCsvFallback(ctx, lane, data, csvFallbackTerminalOutput(redisTxn, redisErr), sqsClient, queueURL, msg, redriveMaxReceiveCount)
}

// handleCsvFallbackRCS sends ZapCash RCS from a CSV lane. Tech audit only — no Core RCS tables.
func handleCsvFallbackRCS(ctx context.Context, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	lane, ok := resolveCsvFallbackLane(data, queueURL, variables.RCS)
	if !ok {
		return false, false
	}

	skipSend, campaignDuplicate, redisTxn, redisErr, err := claimCsvFallbackSend(data, msg)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback RCS redis claim failed: %v", data.Client, data.EventId, err))
		return false, false
	}
	if skipSend {
		if redisErr == csvFallbackAttempted {
			return replayStampedCsvFallback(ctx, lane, data, sqsClient, queueURL, msg)
		}
		if csvFallbackClaimInFlight(redisTxn, redisErr) {
			return false, false
		}
		return finishCsvFallback(ctx, lane, data, csvFallbackTerminalOutput(redisTxn, redisErr), sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if campaignDuplicate {
		return rejectCsvFallback(ctx, lane, data, campaignDuplicateError(data), sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}

	data.CommId = sdkServices.ResolveCommID(data.CommId, data.Client)
	if !AssignVendor(&data) {
		return rejectCsvFallback(ctx, lane, data, csvFallbackInactiveVendor, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if csvFallbackSendPaused(data) {
		releaseMarketingDispatchClaims(data)
		return false, false
	}

	attempted := false
	result, sendErr := rcs.SendRcsWithAttemptGuard(data, func() error {
		attempted = true
		return stampCsvFallbackAttempt(data)
	})
	if result.Held || !result.Processed {
		if sendErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback RCS send failed: %v", data.Client, data.EventId, sendErr))
		}
		if !attempted {
			releaseMarketingDispatchClaims(data)
		}
		return false, false
	}

	output := result.OutputAudit
	if output == nil {
		output = map[string]interface{}{"IsSent": result.Accepted, "TransactionId": result.TransactionID}
	}
	responseMessage := strings.TrimSpace(result.ResponseMessage)
	outcome := "submitted"
	if !result.Accepted {
		outcome = "rejected"
		if responseMessage == "" {
			responseMessage = "RCS provider rejected the request"
		}
		output["ResponseMessage"] = responseMessage
	}
	if err := channelHelper.SealRedisTerminalResult(data, result.TransactionID, result.TransactionID, outcome, responseMessage, time.Now()); err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback RCS seal failed: %v", data.Client, data.EventId, err))
		if attempted {
			return finishCsvFallbackWithoutSeal(ctx, lane, data, output, sqsClient, queueURL, msg)
		}
		return false, false
	}
	return finishCsvFallback(ctx, lane, data, output, sqsClient, queueURL, msg, redriveMaxReceiveCount)
}

// handleCsvFallbackIVR dials ZapCash IVR from a CSV lane. The ivr_attempted stamp
// still guards against a second dial; Core IVR tables are not written.
func handleCsvFallbackIVR(ctx context.Context, data sdkModels.CommApiRequestBody, dbMappedData map[string]interface{}, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	lane, ok := resolveCsvFallbackLane(data, queueURL, variables.IVR)
	if !ok {
		return false, false
	}

	skipSend, campaignDuplicate, redisTxn, redisErr, err := claimCsvFallbackSend(data, msg)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback IVR redis claim failed: %v", data.Client, data.EventId, err))
		return false, false
	}
	if skipSend {
		return replayCsvFallbackIVR(ctx, lane, data, sqsClient, queueURL, msg, redisTxn, redisErr, redriveMaxReceiveCount)
	}
	if campaignDuplicate {
		return rejectCsvFallback(ctx, lane, data, campaignDuplicateError(data), sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}

	data.CommId = sdkServices.ResolveCommID(data.CommId, data.Client)
	if !AssignVendor(&data) {
		return rejectCsvFallback(ctx, lane, data, csvFallbackInactiveVendor, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if csvFallbackSendPaused(data) {
		releaseMarketingDispatchClaims(data)
		return false, false
	}

	if dbMappedData == nil {
		dbMappedData = map[string]interface{}{}
	}
	dbMappedData["CommId"] = data.CommId
	result := ivr.SendAttemptWithoutCoreAudits(ctx, &data, dbMappedData)
	switch {
	case result.InactiveVendor:
		return rejectCsvFallback(ctx, lane, data, csvFallbackInactiveVendor, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	case result.AlreadyMarked:
		_, txn, errMsg, getErr := redis.GetMobileDataFromRedis(config.Configs.CommIdempotentKey, channelHelper.GenerateRedisKeyForRequest(data), redis.RDB)
		if getErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback IVR claim read failed: %v", data.Client, data.EventId, getErr))
			return false, false
		}
		return replayCsvFallbackIVR(ctx, lane, data, sqsClient, queueURL, msg, txn, errMsg, redriveMaxReceiveCount)
	case !result.DeferredPersist:
		// Stamp failure, rate-limit cancel, or send pause: nothing was dialed.
		return false, false
	}
	return finishCsvFallback(ctx, lane, data, result.OutputAudit, sqsClient, queueURL, msg, redriveMaxReceiveCount)
}

func replayCsvFallbackIVR(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redisTxn, redisErr string, redriveMaxReceiveCount int) (bool, bool) {
	if marketingRedisClaimBlank(redisTxn, redisErr) {
		return false, false
	}
	// ivr_attempted is a dial in flight (or a task that died mid-call). Never
	// redial; record it only when the message is about to reach the DLQ.
	if ZapCashIvrClaimInFlight(variables.IVR, redisTxn, redisErr) && !ShouldForceAckSealedZapCash(msg, redriveMaxReceiveCount) {
		return true, false
	}
	output := csvFallbackTerminalOutput(redisTxn, redisErr)
	if zapCashSealedClaimAccepted(redisTxn, redisErr) {
		output["IsSent"] = true
		delete(output, "ResponseMessage")
	}
	return finishCsvFallback(ctx, lane, data, output, sqsClient, queueURL, msg, redriveMaxReceiveCount)
}

// handleCsvFallbackPush sends ZapCash PUSH from a CSV lane. processMessage has
// already taken the PUSH EventId claim; this records one Tech audit row per
// message instead of Core per-token rows.
func handleCsvFallbackPush(ctx context.Context, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	lane, ok := resolveCsvFallbackLane(data, queueURL, variables.PUSH)
	if !ok {
		return false, false
	}
	if approximateReceiveCount(msg) > 1 {
		recorded, err := csvFallbackAuditRecorded(ctx, lane, data)
		if err != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback PUSH audit lookup failed: %w", data.Client, data.EventId, err))
			releaseOwnedEventClaim(ctx, data, queueURL)
			return false, false
		}
		if recorded {
			return deleteCsvFallback(ctx, lane, data, sqsClient, queueURL, msg)
		}
	}
	vendorAssigned := AssignVendor(&data)
	if vendorAssigned && csvFallbackSendPaused(data) {
		releaseOwnedEventClaim(ctx, data, queueURL)
		return false, false
	}
	ownsCampaign, err := claimCampaignSend(data)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback PUSH campaign claim failed: %v", data.Client, data.EventId, err))
		releaseOwnedEventClaim(ctx, data, queueURL)
		return false, false
	}
	if !ownsCampaign {
		return rejectCsvFallbackPush(ctx, lane, data, campaignDuplicateError(data), sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}

	nurtureClaimed, err := zapCashNurtureClaimed(data)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback PUSH nurture claim check failed: %v", data.Client, data.EventId, err))
		releaseOwnedEventClaim(ctx, data, queueURL)
		return false, false
	}
	if nurtureClaimed {
		return rejectCsvFallbackPush(ctx, lane, data, channelHelper.ZapCashNurtureDuplicateMessage, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}
	if !vendorAssigned {
		return rejectCsvFallbackPush(ctx, lane, data, csvFallbackInactiveVendor, sqsClient, queueURL, msg, redriveMaxReceiveCount)
	}

	result, err := push.Send(ctx, data)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] csvfallback PUSH processing failed: %w", data.Client, data.CommId, data.EventId, err))
	}
	if result.Superseded {
		return false, false
	}
	if !PushAttemptDeletesSQS(result) {
		// Noted devices are not resubmitted when the batch retries.
		_ = notePushFreshTerminals(data, result.FreshOutputAudits)
		releaseOwnedEventClaim(ctx, data, queueURL)
		return result.Processed, false
	}

	txn, errMsg := ZapCashPushClaimSeal(result)
	output := CsvFallbackPushOutput(result, txn, errMsg)
	if sealErr := sealZapCashPushClaim(data, queueURL, txn, errMsg); sealErr != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback PUSH seal failed: %v", data.Client, data.EventId, sealErr))
		noteErr := notePushFreshTerminals(data, result.FreshOutputAudits)
		processed, deleted := finishCsvFallbackWithoutSeal(ctx, lane, data, output, sqsClient, queueURL, msg)
		if !deleted && noteErr == nil {
			releaseOwnedEventClaim(ctx, data, queueURL)
		}
		return processed, deleted
	}
	_ = notePushFreshTerminals(data, result.FreshOutputAudits)
	return finishCsvFallback(ctx, lane, data, output, sqsClient, queueURL, msg, redriveMaxReceiveCount)
}

func rejectCsvFallbackPush(ctx context.Context, lane csvfallback.Lane, data sdkModels.CommApiRequestBody, reason string, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message, redriveMaxReceiveCount int) (bool, bool) {
	if err := sealZapCashPushClaim(data, queueURL, "", reason); err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] csvfallback PUSH seal failed: %v", data.Client, data.EventId, err))
		return false, false
	}
	return finishCsvFallback(ctx, lane, data, csvFallbackTerminalOutput("", reason), sqsClient, queueURL, msg, redriveMaxReceiveCount)
}

// CsvFallbackPushOutput collapses a finished PUSH attempt into one audit row:
// sent when any device was submitted, otherwise the first device error code.
func CsvFallbackPushOutput(result push.Result, transactionID, errorMessage string) map[string]interface{} {
	if result.Submitted > 0 {
		return map[string]interface{}{"IsSent": true, "TransactionId": transactionID}
	}
	reason := strings.TrimSpace(errorMessage)
	for _, output := range result.OutputAudits {
		if code, _ := output["ErrorCode"].(string); strings.TrimSpace(code) != "" {
			reason = strings.TrimSpace(code)
			break
		}
	}
	if reason == "" {
		reason = "push terminal"
	}
	return map[string]interface{}{"IsSent": false, "ResponseMessage": reason}
}
