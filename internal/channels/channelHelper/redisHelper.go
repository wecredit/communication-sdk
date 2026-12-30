package channelHelper

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/internal/models/redisModels"
	"github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/utils"
)

// ErrWhatsappProcessRequired rejects a flagged WeCredit WhatsApp row that has no process.
var ErrWhatsappProcessRequired = errors.New("whatsapp process is required to skip the mobile check")

// ErrWhatsappAlreadySentForProcess rejects a second send of the same process to the same mobile.
var ErrWhatsappAlreadySentForProcess = errors.New("whatsapp already sent for this process")

// ErrApiEngineSMSProcessRequired rejects an api-engine SMS with no process.
var ErrApiEngineSMSProcessRequired = errors.New("sms process is required")

// ErrApiEngineSMSAlreadySentForProcess rejects a second api-engine SMS of the same process to the same mobile today.
var ErrApiEngineSMSAlreadySentForProcess = errors.New("sms already sent today for this process")

// IsMarketingCampaignRequest is true for CommMarketingInput dispatch (EventId marketing-{id}).
func IsMarketingCampaignRequest(data sdkModels.CommApiRequestBody) bool {
	return strings.HasPrefix(strings.TrimSpace(data.EventId), "marketing-")
}

// IsCsvFallbackCampaignRequest is true for CSV Marketing-bypass WA (EventId csvfallback/...).
func IsCsvFallbackCampaignRequest(data sdkModels.CommApiRequestBody) bool {
	return strings.HasPrefix(strings.TrimSpace(data.EventId), "csvfallback/")
}

// IsCampaignDayCapRequest is true when mobile day-cap / follow-up process keys apply.
func IsCampaignDayCapRequest(data sdkModels.CommApiRequestBody) bool {
	return IsMarketingCampaignRequest(data) || IsCsvFallbackCampaignRequest(data)
}

// GenerateMarketingCampaignDedupKey builds the standalone Redis string key for
// same-day marketing dedup (cleared by daily FlushAll at 1 AM IST).
//
// WeCredit WhatsApp uses client_channel_mobile — one WA send per number until
// flush, no process dimension (unlike SMS). Other channels keep
// mobile_client_process_channel (+ stage when non-zero).
func GenerateMarketingCampaignDedupKey(data sdkModels.CommApiRequestBody) string {
	mobile := strings.TrimSpace(data.Mobile)
	client := strings.ToLower(strings.TrimSpace(data.Client))
	channel := strings.ToUpper(strings.TrimSpace(data.Channel))

	if (client == "wecredit" || client == "trustfin") && channel == "WHATSAPP" {
		return fmt.Sprintf("%s_%s_%s", client, strings.ToLower(channel), mobile)
	}

	// ZapCash CSV rows are per loan, stage, day and slot (the nurture EventId
	// identity); a borrower with two loans at one stage gets both.
	if client == "zapcash" {
		subject := strings.TrimSpace(data.ApplicationNumber)
		if subject == "" {
			subject = "phone:" + mobile
		}
		return fmt.Sprintf("zapcash_%s_%s_%.2f_%s_%s",
			strings.ToLower(channel), subject, data.Stage,
			strings.TrimSpace(data.CampaignDate), zapCashDedupSlot(data.CollectionSlot))
	}

	campaign := strings.ToLower(strings.TrimSpace(data.ProcessName))
	key := fmt.Sprintf("%s_%s_%s_%s", mobile, client, campaign, channel)

	if data.Stage != 0 {
		key += "_" + fmt.Sprintf("%.0f", data.Stage)
	}

	return key
}

// ZapCashNurtureDuplicateMessage is the terminal reason for a ZapCash CSV row
// that nurture already claimed for the same loan, stage, channel, date and slot.
const ZapCashNurtureDuplicateMessage = "zapcash nurture already sent this loan, stage, channel and slot today"

// ZapCashNurtureEventID is the EventId nurture-engine slot mode publishes for a
// ZapCash collection send (GenerateZapCashEventID in pollingServices). The SDK
// claims it as a bare CommIdempotentKey field, so a CSV row can see a same-day
// nurture send. Keep the identity string in step with nurture.
func ZapCashNurtureEventID(data sdkModels.CommApiRequestBody) string {
	customer := strings.TrimSpace(data.ApplicationNumber)
	if customer == "" {
		customer = "phone:" + strings.TrimSpace(data.Mobile)
	}
	identity := strings.Join([]string{
		"zapcash", customer, fmt.Sprintf("%.2f", data.Stage),
		strings.ToUpper(strings.TrimSpace(data.Channel)), strings.TrimSpace(data.CampaignDate), zapCashDedupSlot(data.CollectionSlot),
	}, "|")
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

func zapCashDedupSlot(slot string) string {
	slot = strings.ToLower(strings.TrimSpace(slot))
	if slot == "" {
		return "morning"
	}
	return slot
}

// GenerateWhatsappProcessDedupKey is the flagged marketing WhatsApp key
// {client}_whatsapp_{process}_{mobile}. The 1 AM IST FlushAll deletes every key,
// including this shape, so the claim sets no TTL.
func GenerateWhatsappProcessDedupKey(client, process, mobile string) string {
	client = strings.ToLower(strings.TrimSpace(client))
	if client == "" {
		client = "wecredit"
	}
	return fmt.Sprintf("%s_whatsapp_%s_%s",
		client,
		strings.ToLower(strings.TrimSpace(process)),
		strings.TrimSpace(mobile))
}

// SkipsMarketingWhatsappMobileDayCap is true for a WeCredit or TrustFin WhatsApp follow-up (IsFollowUpMessage = 1).
func SkipsMarketingWhatsappMobileDayCap(data sdkModels.CommApiRequestBody) bool {
	client := strings.ToLower(strings.TrimSpace(data.Client))
	return data.IsFollowUpMessage == 1 &&
		strings.EqualFold(strings.TrimSpace(data.Channel), "WHATSAPP") &&
		(client == "wecredit" || client == "trustfin")
}

// SkipsWeCreditWhatsappMobileDayCap is true for a WeCredit WhatsApp follow-up (IsFollowUpMessage = 1).
func SkipsWeCreditWhatsappMobileDayCap(data sdkModels.CommApiRequestBody) bool {
	return SkipsMarketingWhatsappMobileDayCap(data)
}

// CampaignDuplicateMessage is the terminal duplicate text for a marketing send.
// Flagged WeCredit WhatsApp uses a process message. Unflagged WeCredit WhatsApp
// stays "whatsapp already sent today".
func CampaignDuplicateMessage(data sdkModels.CommApiRequestBody) string {
	client := strings.ToLower(strings.TrimSpace(data.Client))
	channel := strings.ToUpper(strings.TrimSpace(data.Channel))
	if SkipsWeCreditWhatsappMobileDayCap(data) {
		process := strings.ToLower(strings.TrimSpace(data.ProcessName))
		if process == "" {
			return ErrWhatsappProcessRequired.Error()
		}

		return fmt.Sprintf("whatsapp already sent for this process %s mobile %s", process, strings.TrimSpace(data.Mobile))
	}

	if (client == "wecredit" || client == "trustfin") && channel == "WHATSAPP" {
		return fmt.Sprintf("whatsapp already sent today for mobile %s", strings.TrimSpace(data.Mobile))

	}
	return fmt.Sprintf("campaign duplicate: channel %s process %s event_id %s already sent today",
		channel,
		strings.ToLower(strings.TrimSpace(data.ProcessName)),
		strings.TrimSpace(data.EventId))
}

// FlaggedWhatsappClaim records which day-cap keys this attempt created.
type FlaggedWhatsappClaim struct {
	ProcessOwned bool
	MobileOwned  bool
}

// ClaimFlaggedWeCreditWhatsapp claims wecredit_whatsapp_{process}_{mobile}, then
// tries the plain mobile key. A lost mobile SET NX is ignored. A Redis error
// frees the process key this attempt claimed and is returned for retry.
func ClaimFlaggedWeCreditWhatsapp(rdb *goredis.Client, data sdkModels.CommApiRequestBody) (FlaggedWhatsappClaim, error) {
	if strings.TrimSpace(data.ProcessName) == "" {
		return FlaggedWhatsappClaim{}, ErrWhatsappProcessRequired
	}

	eventID := strings.TrimSpace(data.EventId)
	processKey := GenerateWhatsappProcessDedupKey(data.Client, data.ProcessName, data.Mobile)
	owned, err := redis.ClaimMarketingCampaignDedupKey(rdb, processKey, eventID)
	if err != nil {
		return FlaggedWhatsappClaim{}, err
	}

	var claim FlaggedWhatsappClaim
	if owned || campaignDedupValueMatches(rdb, processKey, eventID) {
		claim.ProcessOwned = true
	} else {
		return FlaggedWhatsappClaim{}, ErrWhatsappAlreadySentForProcess
	}

	mobileKey := GenerateMarketingCampaignDedupKey(data)
	mobileOwned, err := redis.ClaimMarketingCampaignDedupKey(rdb, mobileKey, eventID)
	if err != nil {
		if claim.ProcessOwned {
			_ = redis.ReleaseMarketingCampaignDedupKeyIfValue(rdb, processKey, eventID)
		}
		return FlaggedWhatsappClaim{}, err
	}

	claim.MobileOwned = mobileOwned || campaignDedupValueMatches(rdb, mobileKey, eventID)
	return claim, nil
}

// ReleaseFlaggedWeCreditWhatsapp frees only keys whose value is this event id.
// A mobile key owned by another sender is left in place.
func ReleaseFlaggedWeCreditWhatsapp(rdb *goredis.Client, data sdkModels.CommApiRequestBody) {
	eventID := strings.TrimSpace(data.EventId)
	_ = redis.ReleaseMarketingCampaignDedupKeyIfValue(rdb, GenerateWhatsappProcessDedupKey(data.Client, data.ProcessName, data.Mobile), eventID)
	_ = redis.ReleaseMarketingCampaignDedupKeyIfValue(rdb, GenerateMarketingCampaignDedupKey(data), eventID)
}

// GenerateApiEngineSMSProcessDedupKey is {inventoryClient}_sms_{process}_{mobile}.
// The 1 AM IST FlushAll deletes it, so the claim sets no TTL.
func GenerateApiEngineSMSProcessDedupKey(client, process, mobile string) string {
	return fmt.Sprintf("%s_sms_%s_%s",
		strings.ToLower(strings.TrimSpace(client)),
		strings.ToLower(strings.TrimSpace(process)),
		strings.TrimSpace(mobile))
}

// ClaimApiEngineSMSProcessDay allows one api-engine SMS per process and mobile
// until the daily flush. A key already holding this EventId is a redelivery and
// stays owned. Any other Redis error is returned for retry.
func ClaimApiEngineSMSProcessDay(rdb *goredis.Client, data sdkModels.CommApiRequestBody) error {
	if strings.TrimSpace(data.ProcessName) == "" {
		return ErrApiEngineSMSProcessRequired
	}

	eventID := strings.TrimSpace(data.EventId)
	key := GenerateApiEngineSMSProcessDedupKey(InventoryClient(data.Client, data.Source), data.ProcessName, data.Mobile)
	owned, err := redis.ClaimMarketingCampaignDedupKey(rdb, key, eventID)
	if err != nil {
		return err
	}
	if owned {
		return nil
	}
	existing, err := rdb.Get(context.Background(), key).Result()
	if err != nil {
		return fmt.Errorf("read api-engine SMS process day key: %w", err)
	}
	if strings.TrimSpace(existing) == eventID {
		return nil
	}
	return ErrApiEngineSMSAlreadySentForProcess
}

func campaignDedupValueMatches(rdb *goredis.Client, key, eventID string) bool {
	if rdb == nil || eventID == "" {
		return false
	}

	existing, err := rdb.Get(context.Background(), key).Result()
	return err == nil && strings.TrimSpace(existing) == eventID
}

// LegacyMarketingClaimFields returns older CommIdempotentKey fields that may
// hold a terminal for this marketing send before client+channel scoping:
// bare marketing-{id}, then marketing-{id}_{CHANNEL} (uppercase channel, as
// written by the prior channel-only deploy).
//
// Only WeCredit wrote those shapes in production. Trustfin (and any new client)
// starts on marketing-{id}_{client}_{channel} (lowercase), so adopting a
// bare/channel-only field would risk cross-client collisions on the same input
// Id. Returned only when this request's own campaign dedup key already belongs
// to the event. Remove after one daily FlushAll cycle past the client-scoped deploy.
func LegacyMarketingClaimFields(rdb *goredis.Client, data sdkModels.CommApiRequestBody) []string {
	if !IsMarketingCampaignRequest(data) {
		return nil
	}

	client := strings.ToLower(strings.TrimSpace(data.Client))
	if client == "" {
		client = "wecredit"
	}

	if client != "wecredit" {
		return nil
	}

	eventID := strings.TrimSpace(data.EventId)
	ownsDedup := campaignDedupValueMatches(rdb, GenerateMarketingCampaignDedupKey(data), eventID) ||
		(SkipsWeCreditWhatsappMobileDayCap(data) &&
			campaignDedupValueMatches(rdb, GenerateWhatsappProcessDedupKey(data.Client, data.ProcessName, data.Mobile), eventID))
	if !ownsDedup {
		return nil
	}

	fields := []string{eventID}
	if channel := strings.ToUpper(strings.TrimSpace(data.Channel)); channel != "" {
		fields = append(fields, eventID+"_"+channel)
	}

	return fields
}

// LegacyMarketingClaimField is the first legacy field from LegacyMarketingClaimFields.
func LegacyMarketingClaimField(rdb *goredis.Client, data sdkModels.CommApiRequestBody) (string, bool) {
	fields := LegacyMarketingClaimFields(rdb, data)
	if len(fields) == 0 {
		return "", false
	}

	return fields[0], true
}

// GenerateRedisKey creates the legacy Redis field: mobile_CHANNEL_stageInt.
// Prefer GenerateRedisKeyForRequest for new call sites.
func GenerateRedisKey(mobile, channel string, stage float64) string {
	return fmt.Sprintf("%s_%s_%s", mobile, strings.ToUpper(channel), fmt.Sprintf("%.0f", stage))
}

// GenerateRedisKeyForRequest builds the Redis idempotency field for a send attempt.
//
// Priority:
//  1. EventId (durable send identity); marketing-{id} adds _{client}_{channel}
//     (client and channel both lowercased)
//  2. TemplateReference + process + mobile — template-keyed sends without EventId
//  3. Legacy mobile_CHANNEL_stageInt — ZapCash / CreditSea nurture journeys
//
// marketing-{id} is the row Id of a per-channel input table (CommMarketingInput,
// CommWhatsappMarketingInput) with its own IDENTITY sequence, so the same id can
// name an SMS row and a WhatsApp row on the same day — and WeCredit Marketing vs
// TrustFin_Marketing can independently reuse the same numeric Id. Client + channel
// keep those claims from colliding in the shared CommIdempotentKey hash.
//
// CommId is intentionally not used here: it follows WC-<CLIENT>-UUID-ts like other lenders.
func GenerateRedisKeyForRequest(data sdkModels.CommApiRequestBody) string {
	if id := strings.TrimSpace(data.EventId); id != "" {
		channel := strings.ToLower(strings.TrimSpace(data.Channel))
		if (IsMarketingCampaignRequest(data) || IsCsvFallbackCampaignRequest(data)) && channel != "" {
			client := strings.ToLower(strings.TrimSpace(data.Client))
			if client == "" {
				client = "wecredit"
			}

			return id + "_" + client + "_" + channel
		}
		return id
	}
	if ref := strings.TrimSpace(data.TemplateReference); ref != "" {
		process := strings.ToLower(strings.TrimSpace(data.ProcessName))
		return fmt.Sprintf("%s_%s_%s_%s",
			strings.TrimSpace(data.Mobile),
			strings.ToUpper(strings.TrimSpace(data.Channel)),
			process,
			strings.ToLower(ref),
		)
	}
	return GenerateRedisKey(data.Mobile, data.Channel, data.Stage)
}

// UpdateRedisTransactionId updates the transactionId in Redis with standardized error handling.
func UpdateRedisTransactionId(msg sdkModels.CommApiRequestBody, transactionId string) error {
	redisKey := GenerateRedisKeyForRequest(msg)
	err := redis.UpdateTransactionId(redis.RDB, config.Configs.CommIdempotentKey, redisKey, transactionId)
	if err != nil {
		utils.Error(fmt.Errorf("redis update for redisKey: %s transactionId: %s failed: %v", redisKey, transactionId, err))
		return err
	}
	return nil
}

// SealRedisTerminalResult records the provider-attempt timestamp and provider
// identity in the existing idempotency field. It does not alter key lifetime.
func SealRedisTerminalResult(msg sdkModels.CommApiRequestBody, transactionID, providerMessageID, outcome, errorMessage string, hitAt time.Time) error {
	redisKey := GenerateRedisKeyForRequest(msg)
	err := redis.SealTerminalResult(redis.RDB, config.Configs.CommIdempotentKey, redisKey, transactionID, providerMessageID, outcome, errorMessage, hitAt)
	if err != nil {
		utils.Error(fmt.Errorf("redis terminal seal for redisKey %s failed: %v", redisKey, err))
		return err
	}

	return nil
}

// GetRedisTerminalResult reads the existing terminal envelope. Legacy scalar
// values are returned without HitAt so the persistence lane can stamp the same
// completion time the previous synchronous insert would have used.
func GetRedisTerminalResult(msg sdkModels.CommApiRequestBody) (redisModels.MobileChannelRedisData, error) {
	redisKey := GenerateRedisKeyForRequest(msg)
	return redis.GetTerminalResult(redis.RDB, config.Configs.CommIdempotentKey, redisKey)
}

// UpdateRedisErrorMessage updates the errorMessage in Redis with standardized error handling.
func UpdateRedisErrorMessage(msg sdkModels.CommApiRequestBody, errorMessage string) error {
	redisKey := GenerateRedisKeyForRequest(msg)
	err := redis.UpdateErrorMessage(redis.RDB, config.Configs.CommIdempotentKey, redisKey, errorMessage)
	if err != nil {
		utils.Error(fmt.Errorf("redis update for redisKey: %s errorMessage: %s failed: %v", redisKey, errorMessage, err))
		return err
	}
	return nil
}

// ChannelAuditSideWritten is true when the claim already recorded a successful
// Input or Output Core audit for this send attempt.
func ChannelAuditSideWritten(msg sdkModels.CommApiRequestBody, side string) bool {
	redisKey := GenerateRedisKeyForRequest(msg)
	written, err := redis.IsAuditSideWritten(redis.RDB, config.Configs.CommIdempotentKey, redisKey, side)
	if err != nil {
		utils.Error(fmt.Errorf("redis audit-side read for redisKey %s side %s failed: %v", redisKey, side, err))
		return false
	}

	return written
}

// MarkChannelAuditSideWritten stamps inputAuditWritten or outputAuditWritten on
// the existing claim after a successful Core audit insert.
func MarkChannelAuditSideWritten(msg sdkModels.CommApiRequestBody, side string) error {
	redisKey := GenerateRedisKeyForRequest(msg)
	err := redis.MarkAuditSideWritten(redis.RDB, config.Configs.CommIdempotentKey, redisKey, side)
	if err != nil {
		utils.Error(fmt.Errorf("redis audit-side mark for redisKey %s side %s failed: %v", redisKey, side, err))
		return err
	}

	return nil
}

// PersistZapCashAuditIfNeeded writes missing audit destinations once per
// Redis claim and marks each destination after its insert succeeds.
func PersistZapCashAuditIfNeeded(msg sdkModels.CommApiRequestBody, table, side string, row map[string]interface{}) error {
	if !database.HasChannelAuditDestination(msg.Client) {
		return nil
	}
	if redis.RDB == nil {
		return fmt.Errorf("audit repair Redis is unavailable")
	}
	redisKey := GenerateRedisKeyForRequest(msg)
	var tokenBytes [16]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		return fmt.Errorf("create audit repair token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes[:])
	locked, err := redis.AcquireAuditRepairLock(redis.RDB, config.Configs.CommIdempotentKey, redisKey, side, token, 30*time.Second)
	if err != nil {
		return fmt.Errorf("acquire audit repair lock: %w", err)
	}
	if !locked {
		return fmt.Errorf("audit repair busy")
	}
	defer func() {
		if err := redis.ReleaseAuditRepairLock(redis.RDB, config.Configs.CommIdempotentKey, redisKey, side, token); err != nil {
			utils.Error(fmt.Errorf("release audit repair lock redisKey=%s side=%s: %v", redisKey, side, err))
		}
	}()

	coreDone, err := redis.IsAuditSideWritten(redis.RDB, config.Configs.CommIdempotentKey, redisKey, side)
	if err != nil {
		return fmt.Errorf("Core audit-side read failed: %w", err)
	}
	commDone, err := redis.IsCommAuditSideWritten(redis.RDB, config.Configs.CommIdempotentKey, redisKey, side)
	if err != nil {
		return fmt.Errorf("communication audit-side read failed: %w", err)
	}
	result, insertErr := database.InsertRowSyncMissing(msg.Client, table, row, commDone, coreDone)
	if result.CoreWritten {
		if err := MarkChannelAuditSideWritten(msg, side); err != nil {
			utils.Error(fmt.Errorf("Core audit insert ok but Redis mark failed redisKey=%s side=%s: %v", redisKey, side, err))
		}
	}
	if result.CommunicationWritten {
		if err := redis.MarkCommAuditSideWritten(redis.RDB, config.Configs.CommIdempotentKey, redisKey, side); err != nil {
			utils.Error(fmt.Errorf("communication audit insert ok but Redis mark failed redisKey=%s side=%s: %v", redisKey, side, err))
		}
	}
	return insertErr
}
