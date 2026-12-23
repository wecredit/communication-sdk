package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/internal/channels/sms"
	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/internal/persistence"
	"github.com/wecredit/communication-sdk/internal/redis"
	sdkModels "github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	sdkServices "github.com/wecredit/communication-sdk/sdk/services"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
	"gorm.io/gorm"
)

const apiEngineSMSResponseMaxLen = 500

// IsApiEngineSMSDispatch is true for Source=apiengine SMS (never marketing).
func IsApiEngineSMSDispatch(data sdkModels.CommApiRequestBody) bool {
	return channelHelper.IsApiEngineSource(data.Source) &&
		strings.EqualFold(strings.TrimSpace(data.Channel), variables.SMS)
}

func isApiEngineSMSDispatch(data sdkModels.CommApiRequestBody) bool {
	return IsApiEngineSMSDispatch(data)
}

// stampApiEngineInventoryClient rewrites Client to api-engine-* for Source=apiengine SMS
// so Clients/Vendors/TemplateDetails/AssignVendor share inventory identity.
// Non-SMS apiengine payloads keep the wire client (WA/RCS/etc. are out of scope).
func stampApiEngineInventoryClient(data *sdkModels.CommApiRequestBody) {
	if data == nil || !channelHelper.IsApiEngineSource(data.Source) {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(data.Channel), variables.SMS) {
		return
	}
	data.Client = channelHelper.InventoryClient(data.Client, data.Source)
}

// StampApiEngineInventoryClientForTest exposes stampApiEngineInventoryClient.
func StampApiEngineInventoryClientForTest(data *sdkModels.CommApiRequestBody) {
	stampApiEngineInventoryClient(data)
}

func apiEngineSMSOutputWriteEnabled() bool {
	flag := strings.TrimSpace(config.Configs.ApiEngineSmsOutputWrite)
	if flag == "" {
		return true
	}
	return !strings.EqualFold(flag, "false")
}

func apiEngineAsyncActive(client, channel string) bool {
	return persistence.AsyncEnabled(client, channel) && persistence.WriterActive(client, channel)
}

// ApiEngineSmsOutputTarget returns the Marketing pool + table for an inventory client.
func ApiEngineSmsOutputTarget(inventoryClient string) (*gorm.DB, string) {
	switch strings.ToLower(strings.TrimSpace(inventoryClient)) {
	case channelHelper.InventoryAPIEngineTrustfin:
		return database.DBTrustfinMarketing, variables.ApiEngineTrustfinSMSOutputTable
	case channelHelper.InventoryAPIEngineWeCredit:
		return database.DBMarketing, variables.ApiEngineWeCreditSMSOutputTable
	default:
		return nil, ""
	}
}

// EnsureApiEngineSMSAuditTarget fails closed when the inventory client has no
// live Marketing/TrustFin pool (or is not an api-engine inventory client).
func EnsureApiEngineSMSAuditTarget(wireOrInventoryClient, source string) error {
	inventory := channelHelper.InventoryClient(wireOrInventoryClient, source)
	db, table := ApiEngineSmsOutputTarget(inventory)
	if db == nil || table == "" {
		return fmt.Errorf("no api-engine SMS output target for inventory client %q", inventory)
	}
	return nil
}

// ApiEngineSmsOutputTargetForTest exposes ApiEngineSmsOutputTarget.
func ApiEngineSmsOutputTargetForTest(inventoryClient string) (*gorm.DB, string) {
	return ApiEngineSmsOutputTarget(inventoryClient)
}

// EnsureApiEngineSMSAuditTargetForTest exposes EnsureApiEngineSMSAuditTarget.
func EnsureApiEngineSMSAuditTargetForTest(wireOrInventoryClient, source string) error {
	return EnsureApiEngineSMSAuditTarget(wireOrInventoryClient, source)
}

func handleApiEngineSMS(ctx context.Context, data sdkModels.CommApiRequestBody, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message) (bool, bool) {
	if strings.TrimSpace(data.EventId) == "" {
		utils.Error(fmt.Errorf("[Client:%s] api-engine SMS missing EventId; refusing send", data.Client))
		deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete api-engine SMS without EventId: %v", delErr))
		}
		return true, deleted
	}

	// Fail closed before claim/send: a nil Marketing pool after a successful
	// vendor hit leaves Redis sealed, SQS hold-ACK'd, and ops with no durable row.
	if err := EnsureApiEngineSMSAuditTarget(data.Client, data.Source); err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS refusing send: %v", data.Client, data.EventId, err))
		return false, false
	}

	receiveCount := approximateReceiveCount(msg)
	skipSend, redisTxn, redisErr, claimErr := claimOrSkipLenderSend(data)
	if claimErr != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS redis claim failed: %v", data.Client, data.EventId, claimErr))
		return false, false
	}

	if skipSend && marketingRedisClaimBlank(redisTxn, redisErr) && ZapCashBlankClaimShouldReclaim(redisTxn, redisErr, receiveCount) {
		redisKey := channelHelper.GenerateRedisKeyForRequest(data)
		if relErr := redis.ReleaseMobileChannelHashField(redis.RDB, config.Configs.CommIdempotentKey, redisKey); relErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS reclaim release failed: %v", data.Client, data.EventId, relErr))
			return false, false
		}
		skipSend, redisTxn, redisErr, claimErr = claimOrSkipLenderSend(data)
		if claimErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS re-claim failed: %v", data.Client, data.EventId, claimErr))
			return false, false
		}
	}

	if skipSend {
		if !marketingRedisClaimBlank(redisTxn, redisErr) {
			data.CommId = sdkServices.ResolveCommID(data.CommId, data.Client)
			replay := enrichApiEngineReplayResult(data, sms.TerminalReplayResult(data, redisTxn, redisErr))
			if err := persistApiEngineSMSOutput(ctx, data, replay); err != nil {
				utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS replay audit failed: %v", data.Client, data.EventId, err))
				return false, false
			}
		}
		deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete api-engine SMS skip/replay: %v", delErr))
		}
		return true, deleted
	}

	data.CommId = sdkServices.ResolveCommID(data.CommId, data.Client)

	if !AssignVendor(&data) {
		const inactiveVendorMsg = "requested vendor is not active"
		_ = channelHelper.UpdateRedisErrorMessage(data, inactiveVendorMsg)
		rejectResult := apiEngineAssignVendorRejectResult(data, inactiveVendorMsg)
		if writeErr := persistApiEngineSMSOutput(ctx, data, rejectResult); writeErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS AssignVendor reject audit failed: %v", data.Client, data.EventId, writeErr))
			return false, false
		}
		return rejectRequestedVendor(ctx, data, sqsClient, queueURL, msg)
	}

	if dayErr := channelHelper.ClaimApiEngineSMSProcessDay(redis.RDB, data); dayErr != nil {
		if !errors.Is(dayErr, channelHelper.ErrApiEngineSMSAlreadySentForProcess) && !errors.Is(dayErr, channelHelper.ErrApiEngineSMSProcessRequired) {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS process day claim failed: %v", data.Client, data.EventId, dayErr))
			_ = redis.ReleaseMobileChannelHashField(redis.RDB, config.Configs.CommIdempotentKey, channelHelper.GenerateRedisKeyForRequest(data))
			return false, false
		}

		return rejectApiEngineSMSDuplicate(ctx, data, dayErr.Error(), sqsClient, queueURL, msg)
	}

	result, err := sms.SendSmsByProcessWithContext(ctx, data)
	if err != nil {
		utils.Error(fmt.Errorf("[Client:%s CommId:%s EventId:%s] api-engine SMS send error: %v", data.Client, data.CommId, data.EventId, err))
	}

	if result.AckSQS {
		if writeErr := persistApiEngineSMSOutput(ctx, data, result); writeErr != nil {
			utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS output write failed: %v", data.Client, data.EventId, writeErr))
			return false, false
		}
		deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
		if !deleted {
			utils.Error(fmt.Errorf("failed to delete api-engine SMS after send: %v", delErr))
		}
		return result.Processed, deleted
	}

	utils.Info(fmt.Sprintf("[Client:%s CommId:%s EventId:%s] retaining SQS for non-terminal api-engine SMS",
		data.Client, data.CommId, data.EventId))
	return false, false
}

// enrichApiEngineReplayResult re-resolves vendor + account/sender for sealed
// Redis replay when the wire payload omitted them (common on repair audits).
func enrichApiEngineReplayResult(data sdkModels.CommApiRequestBody, result sms.SendSmsResult) sms.SendSmsResult {
	vendor := channelHelper.FirstNonEmpty(result.ResolvedVendor, data.Vendor)
	if strings.TrimSpace(vendor) == "" {
		tmp := data
		if AssignVendor(&tmp) {
			vendor = strings.TrimSpace(tmp.Vendor)
		}
	}
	if strings.TrimSpace(result.ResolvedVendor) == "" {
		result.ResolvedVendor = vendor
	}
	if strings.TrimSpace(result.AccountName) != "" && strings.TrimSpace(result.SenderId) != "" {
		return result
	}
	if strings.TrimSpace(vendor) == "" {
		return result
	}
	acct, ok := channelHelper.SelectVendorAccount(
		channelHelper.InventoryClient(data.Client, data.Source),
		data.Channel,
		vendor,
	)
	if !ok {
		return result
	}
	if strings.TrimSpace(result.AccountName) == "" {
		result.AccountName = acct.AccountName
	}
	if strings.TrimSpace(result.SenderId) == "" {
		result.SenderId = acct.SenderId
	}
	return result
}

// rejectApiEngineSMSDuplicate seals the EventId claim with the duplicate reason,
// writes a not-sent audit row, and deletes the message without a vendor hit.
func rejectApiEngineSMSDuplicate(ctx context.Context, data sdkModels.CommApiRequestBody, reason string, sqsClient *sqs.SQS, queueURL string, msg *sqs.Message) (bool, bool) {
	if err := channelHelper.UpdateRedisErrorMessage(data, reason); err != nil {
		return false, false
	}
	if err := persistApiEngineSMSOutput(ctx, data, apiEngineFailedResult(data, reason)); err != nil {
		utils.Error(fmt.Errorf("[Client:%s EventId:%s] api-engine SMS duplicate audit failed: %v", data.Client, data.EventId, err))
		return false, false
	}

	utils.Info(fmt.Sprintf("[Client:%s CommId:%s EventId:%s] api-engine SMS skipped: %s", data.Client, data.CommId, data.EventId, reason))
	deleted, delErr := deleteMessage(ctx, sqsClient, queueURL, msg, data)
	if !deleted {
		utils.Error(fmt.Errorf("failed to delete api-engine SMS duplicate: %v", delErr))
	}

	return true, deleted
}

// apiEngineAssignVendorRejectResult builds a terminal failed audit for catalog gaps.
func apiEngineAssignVendorRejectResult(data sdkModels.CommApiRequestBody, message string) sms.SendSmsResult {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "requested vendor is not active"
	}
	return apiEngineFailedResult(data, msg)
}

// apiEngineFailedResult is a terminal not-sent result that acknowledges SQS.
func apiEngineFailedResult(data sdkModels.CommApiRequestBody, msg string) sms.SendSmsResult {
	return sms.SendSmsResult{
		Processed:      true,
		AckSQS:         true,
		Accepted:       false,
		ResolvedVendor: strings.TrimSpace(data.Vendor),
		DBData: map[string]interface{}{
			"IsSent":          0,
			"ResponseMessage": msg,
			"TransactionId":   "",
		},
	}
}

// EnrichApiEngineReplayResultForTest exposes enrichApiEngineReplayResult.
func EnrichApiEngineReplayResultForTest(data sdkModels.CommApiRequestBody, result sms.SendSmsResult) sms.SendSmsResult {
	return enrichApiEngineReplayResult(data, result)
}

// ApiEngineAssignVendorRejectResultForTest exposes apiEngineAssignVendorRejectResult.
func ApiEngineAssignVendorRejectResultForTest(data sdkModels.CommApiRequestBody, message string) sms.SendSmsResult {
	return apiEngineAssignVendorRejectResult(data, message)
}

func persistApiEngineSMSOutput(ctx context.Context, data sdkModels.CommApiRequestBody, result sms.SendSmsResult) error {
	if !apiEngineSMSOutputWriteEnabled() {
		return nil
	}
	inventory := channelHelper.InventoryClient(data.Client, data.Source)
	if exists, err := apiEngineSMSOutputExists(inventory, data.EventId); err != nil {
		return err
	} else if exists {
		return nil
	}
	if apiEngineAsyncActive(inventory, data.Channel) {
		return enqueueApiEngineSMS(ctx, data, result)
	}
	return writeApiEngineSMSOutputSync(data, result)
}

func apiEngineSMSOutputExists(inventoryClient, eventID string) (bool, error) {
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return false, nil
	}
	db, table := ApiEngineSmsOutputTarget(inventoryClient)
	if db == nil || table == "" {
		return false, nil
	}
	var n int64
	err := db.Raw(fmt.Sprintf("SELECT TOP 1 1 FROM %s WHERE event_id = ?", table), eventID).Scan(&n).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("api-engine SMS output exists check: %w", err)
	}
	return n == 1, nil
}

func enqueueApiEngineSMS(ctx context.Context, data sdkModels.CommApiRequestBody, result sms.SendSmsResult) error {
	terminal, err := channelHelper.GetRedisTerminalResult(data)
	if err != nil {
		return fmt.Errorf("read sealed api-engine SMS terminal: %w", err)
	}

	record, err := persistence.ApiEngineSMSRecord(data, result.DBData, terminal, result.AccountName, result.SenderId)
	if errors.Is(err, persistence.ErrMissingHitAt) {
		hitAt := time.Now()
		terminal.TransactionId = firstNonBlankPersistenceValue(terminal.TransactionId, result.TransactionID, fmt.Sprint(result.DBData["TransactionId"]))
		terminal.ProviderMessageID = firstNonBlankPersistenceValue(terminal.ProviderMessageID, terminal.TransactionId)
		terminal.Outcome = strings.TrimSpace(terminal.Outcome)
		if terminal.Outcome == "" {
			if result.Accepted || terminal.TransactionId != "" {
				terminal.Outcome = "submitted"
			} else {
				terminal.Outcome = "rejected"
			}
		}
		terminal.ErrorMessage = firstNonBlankPersistenceValue(terminal.ErrorMessage, fmt.Sprint(result.DBData["ResponseMessage"]))
		if sealErr := channelHelper.SealRedisTerminalResult(data, terminal.TransactionId, terminal.ProviderMessageID, terminal.Outcome, terminal.ErrorMessage, hitAt); sealErr != nil {
			return fmt.Errorf("seal api-engine SMS terminal timestamp: %w", sealErr)
		}
		terminal.HitAt = hitAt.UTC().Format(time.RFC3339Nano)
		record, err = persistence.ApiEngineSMSRecord(data, result.DBData, terminal, result.AccountName, result.SenderId)
	}
	if err != nil {
		return err
	}

	_, err = persistence.EnqueueDurably(ctx, record)
	return err
}

func writeApiEngineSMSOutputSync(data sdkModels.CommApiRequestBody, result sms.SendSmsResult) error {
	inventory := channelHelper.InventoryClient(data.Client, data.Source)
	db, table := ApiEngineSmsOutputTarget(inventory)
	if db == nil || table == "" {
		return fmt.Errorf("no api-engine SMS output target for inventory client %q", inventory)
	}

	isSent := 0
	if result.Accepted || result.DBData["IsSent"] == 1 || result.DBData["IsSent"] == true {
		isSent = 1
	}

	txn := strings.TrimSpace(result.TransactionID)
	if txn == "" {
		if v, ok := result.DBData["TransactionId"].(string); ok {
			txn = strings.TrimSpace(v)
		}
	}

	respMsg := ""
	if v, ok := result.DBData["ResponseMessage"].(string); ok {
		respMsg = strings.TrimSpace(v)
	}
	if len(respMsg) > apiEngineSMSResponseMaxLen {
		respMsg = respMsg[:apiEngineSMSResponseMaxLen]
	}

	dltID := int64(0)
	if v, ok := result.DBData["DltTemplateId"].(int64); ok {
		dltID = v
	}

	vendor := strings.TrimSpace(result.ResolvedVendor)
	if vendor == "" {
		vendor = strings.TrimSpace(data.Vendor)
	}

	// Prefer sealed pre-call HitAt so slow sends / replay keep the attempt time.
	hitTime := time.Now().UTC().Add(5*time.Hour + 30*time.Minute)
	if terminal, termErr := channelHelper.GetRedisTerminalResult(data); termErr == nil {
		if raw := strings.TrimSpace(terminal.HitAt); raw != "" {
			if parsed, parseErr := time.Parse(time.RFC3339Nano, raw); parseErr == nil {
				hitTime = parsed.In(apiEngineMarketingLocation)
			}
		}
	}

	row := map[string]interface{}{
		"mobile":           strings.TrimSpace(data.Mobile),
		"process":          strings.TrimSpace(data.ProcessName),
		"vendor":           vendor,
		"transaction_id":   txn,
		"is_sent":          isSent,
		"dlt_template_id":  dltID,
		"api_source":       strings.ToLower(vendor) + "_api_engine",
		"client":           strings.ToLower(strings.TrimSpace(data.Client)),
		"event_id":         strings.TrimSpace(data.EventId),
		"comm_id":          strings.TrimSpace(data.CommId),
		"hit_time":         hitTime,
		"response_message": respMsg,
		"account_name":     strings.TrimSpace(result.AccountName),
		"sender_id":        strings.TrimSpace(result.SenderId),
	}

	return database.InsertData(table, db, row)
}

var apiEngineMarketingLocation = time.FixedZone("IST", 5*60*60+30*60)
