package redis

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/wecredit/communication-sdk/internal/models/redisModels"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"gorm.io/gorm"
)

// ClaimCollectionAfternoonKey reserves one ZapCash afternoon collection send.
// dispatch. It is a standalone Redis string so it never shares lifecycle with
// the legacy COMM_IDEMPOTENT_KEY hash.
func ClaimCollectionAfternoonKey(rdb *redis.Client, key, claimToken string, ttl time.Duration) (bool, error) {
	claimed, err := rdb.SetNX(context.Background(), key, claimToken, ttl).Result()
	if err != nil {
		return false, fmt.Errorf("claim collection afternoon key %s: %w", key, err)
	}
	return claimed, nil
}

// ReleaseCollectionAfternoonKey removes a claim only when it is still owned
// by claimToken. This avoids deleting a later claimant after an expiry race.
func ReleaseCollectionAfternoonKey(rdb *redis.Client, key, claimToken string) (bool, error) {
	const script = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`
	released, err := rdb.Eval(context.Background(), script, []string{key}, claimToken).Int()
	if err != nil {
		return false, fmt.Errorf("release collection afternoon key %s: %w", key, err)
	}
	return released == 1, nil
}

func GetPushClaimedAt(commIdempotentKey, redisKey string, rdb *redis.Client) (time.Time, bool, error) {
	value, err := rdb.HGet(context.Background(), commIdempotentKey, redisKey).Result()
	if err == redis.Nil {
		return time.Time{}, false, nil
	}

	if err != nil {
		return time.Time{}, false, err
	}

	var data redisModels.MobileChannelRedisData
	if err := json.Unmarshal([]byte(value), &data); err != nil || data.ClaimedAtUnix <= 0 {
		return time.Time{}, true, nil
	}

	return time.Unix(data.ClaimedAtUnix, 0), true, nil
}

func GetPushAttemptCount(commIdempotentKey, redisKey string, rdb *redis.Client) (int, bool, error) {
	value, err := rdb.HGet(context.Background(), commIdempotentKey, redisKey).Result()
	if err == redis.Nil {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}

	var data redisModels.MobileChannelRedisData
	if err := json.Unmarshal([]byte(value), &data); err != nil {
		return 0, true, nil
	}
	return data.AttemptCount, true, nil
}

func GetPushClaimID(commIdempotentKey, redisKey string, rdb *redis.Client) (string, bool, error) {
	value, err := rdb.HGet(context.Background(), commIdempotentKey, redisKey).Result()
	if err == redis.Nil {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var data redisModels.MobileChannelRedisData
	if err := json.Unmarshal([]byte(value), &data); err != nil {
		return "", true, nil
	}
	return data.ClaimID, true, nil
}

func GetPushOutcome(commIdempotentKey, redisKey string, rdb *redis.Client) (string, bool, error) {
	value, err := rdb.HGet(context.Background(), commIdempotentKey, redisKey).Result()
	if err == redis.Nil {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var data redisModels.MobileChannelRedisData
	if err := json.Unmarshal([]byte(value), &data); err != nil {
		return "", true, nil
	}
	return data.Outcome, true, nil
}

func SetPushClaimKey(rdb *redis.Client, commIdempotentKey, redisKey string) (string, error) {
	claimIDBytes := make([]byte, 16)
	if _, err := rand.Read(claimIDBytes); err != nil {
		return "", fmt.Errorf("generate PUSH claim id: %w", err)
	}
	claimID := fmt.Sprintf("%x", claimIDBytes)
	data, err := json.Marshal(redisModels.MobileChannelRedisData{
		ClaimedAtUnix: time.Now().UTC().Unix(),
		ClaimID:       claimID,
	})
	if err != nil {
		return "", fmt.Errorf("marshal PUSH claim: %w", err)
	}

	created, err := rdb.HSetNX(context.Background(), commIdempotentKey, redisKey, string(data)).Result()
	if err != nil {
		return "", err
	}

	if !created {
		return "", fmt.Errorf("key %s already exists in redis", redisKey)
	}

	return claimID, nil
}

func ReclaimExpiredPushClaim(rdb *redis.Client, commIdempotentKey, redisKey string, cutoff time.Time) (bool, error) {
	const script = `
local val = redis.call('HGET', KEYS[1], ARGV[1])
if val == false or string.sub(val, 1, 1) ~= '{' then return 0 end
local claimed = string.match(val, '"claimedAtUnix"%s*:%s*(%d+)')
if claimed == nil or tonumber(claimed) > tonumber(ARGV[2]) then return 0 end
if string.match(val, '"transactionId"%s*:%s*"[^"]+"') then return 0 end
if string.match(val, '"errorMessage"%s*:%s*"[^"]+"') then return 0 end
return redis.call('HDEL', KEYS[1], ARGV[1])
`

	result, err := rdb.Eval(context.Background(), script, []string{commIdempotentKey}, redisKey, fmt.Sprintf("%d", cutoff.UTC().Unix())).Int()
	if err != nil {
		return false, fmt.Errorf("reclaim expired PUSH claim %s: %w", redisKey, err)
	}

	return result > 0, nil
}

// ReclaimUnstampedPushClaim deletes an EventId field only when it is still the
// empty string written before AdoptBlankPushClaim. A stamped claim is left alone.
func ReclaimUnstampedPushClaim(rdb *redis.Client, commIdempotentKey, redisKey string) (bool, error) {
	if rdb == nil {
		return false, fmt.Errorf("redis client is nil")
	}
	const script = `
local val = redis.call('HGET', KEYS[1], ARGV[1])
if val ~= '' then
  return 0
end
return redis.call('HDEL', KEYS[1], ARGV[1])
`
	deleted, err := rdb.Eval(context.Background(), script, []string{commIdempotentKey}, redisKey).Int()
	if err != nil {
		return false, fmt.Errorf("reclaim unstamped PUSH claim %s: %w", redisKey, err)
	}
	return deleted > 0, nil
}

// AdoptBlankPushClaim replaces a blank EventId field with a claim id.
// A redelivery can see that id and leave the live worker's FCM retry alone.
func AdoptBlankPushClaim(rdb *redis.Client, commIdempotentKey, redisKey string) (string, error) {
	if rdb == nil {
		return "", fmt.Errorf("redis client is nil")
	}
	claimIDBytes := make([]byte, 16)
	if _, err := rand.Read(claimIDBytes); err != nil {
		return "", fmt.Errorf("generate PUSH claim id: %w", err)
	}
	claimID := fmt.Sprintf("%x", claimIDBytes)
	payload, err := json.Marshal(redisModels.MobileChannelRedisData{
		ClaimedAtUnix: time.Now().UTC().Unix(),
		ClaimID:       claimID,
	})
	if err != nil {
		return "", fmt.Errorf("marshal PUSH claim: %w", err)
	}

	const script = `
local val = redis.call('HGET', KEYS[1], ARGV[1])
if val ~= '' then
  return ''
end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
return ARGV[3]
`
	raw, err := rdb.Eval(context.Background(), script, []string{commIdempotentKey}, redisKey, string(payload), claimID).Result()
	if err != nil {
		return "", fmt.Errorf("stamp PUSH event claim: %w", err)
	}
	stamped, _ := raw.(string)
	if stamped == "" {
		return "", fmt.Errorf("PUSH event claim was not blank")
	}
	return stamped, nil
}

// ReleaseBlankClaimIfOwner deletes an in-flight EventId field only when claimID
// still owns it and no terminal outcome has been written.
func ReleaseBlankClaimIfOwner(rdb *redis.Client, commIdempotentKey, redisKey, claimID string) (bool, error) {
	if rdb == nil {
		return false, fmt.Errorf("redis client is nil")
	}
	claimID = strings.TrimSpace(claimID)
	if claimID == "" {
		return false, fmt.Errorf("PUSH claim id is required")
	}
	const script = `
local val = redis.call('HGET', KEYS[1], ARGV[1])
if val == false or val == '' or string.sub(val, 1, 1) ~= '{' then
  return 0
end
if string.match(val, '"transactionId"%s*:%s*"[^"]+"') then return 0 end
if string.match(val, '"errorMessage"%s*:%s*"[^"]+"') then return 0 end
local id = string.match(val, '"claimId"%s*:%s*"([^"]+)"')
if id ~= ARGV[2] then return 0 end
return redis.call('HDEL', KEYS[1], ARGV[1])
`
	released, err := rdb.Eval(context.Background(), script, []string{commIdempotentKey}, redisKey, claimID).Int()
	if err != nil {
		return false, fmt.Errorf("release PUSH event claim %s: %w", redisKey, err)
	}
	return released > 0, nil
}

// Function to store data into redis from db
func StoreDataInRedis(query string, db *gorm.DB, RDB *redis.Client, redisKey string) error {
	pipe := RDB.Pipeline()
	// Execute the query and fetch the result
	var result []string
	// Hot-path dedupe success logging is intentionally disabled; Redis failures remain visible.
	// utils.Info("Running dedupe query..")
	err := db.Raw(query).Scan(&result).Error
	if err != nil {
		return fmt.Errorf("failed to execute query: %v", err) // You might want to handle this differently
	}
	// utils.Info("Dedupe query execution completed.")

	// // Store the JSON data in Redis
	ctx := context.Background()

	pipe.SAdd(ctx, redisKey, result)
	_, err = pipe.Exec(ctx)
	if err != nil {
		return fmt.Errorf("failed to store data in Redis: %v", err) // You might want to handle this differently
	}

	// Hot-path Redis write success logging is intentionally disabled; failures remain visible.
	// utils.Info(fmt.Sprintf("Data successfully stored in Redis under key '%s': ", redisKey))
	return nil
}

func InitCreditSeaCounter(ctx context.Context, redisClient *redis.Client, key string, initialValue int) error {
	ok, err := redisClient.SetNX(ctx, key, initialValue, 0).Result()
	if err != nil {
		return err
	}
	if !ok {
		// Key already exists, no need to init
		return nil
	}
	return nil
}

func IncrementCreditSeaCounter(ctx context.Context, redisClient *redis.Client, key string) error {
	return redisClient.Incr(ctx, key).Err()
}

func GetCreditSeaCounter(ctx context.Context, redisClient *redis.Client, key string) (int, error) {
	val, err := redisClient.Get(ctx, key).Int()
	if err == redis.Nil {
		return 0, nil // key not found
	}
	return val, err
}

func ResetCreditSeaCounter(ctx context.Context, redisClient *redis.Client, key string) error {
	return redisClient.Set(ctx, key, 0, 0).Err()
}

// Check if mobile_channel exists and return both transactionId and errorMessage if present
func GetMobileDataFromRedis(CommIdempotentKey string, redisKey string, rdb *redis.Client) (bool, string, string, error) {
	ctx := context.Background()
	val, err := rdb.HGet(ctx, CommIdempotentKey, redisKey).Result()
	if err == redis.Nil {
		// Hot-path Redis miss logging is intentionally disabled; Redis errors remain visible.
		// utils.Info(fmt.Sprintf("[redis]: %s does not exist. Proceed for communication", redisKey))
		return false, "", "", nil
	}
	if err != nil {
		return false, "", "", err
	}

	// Try to parse as JSON first (new format)
	var data redisModels.MobileChannelRedisData
	if err := json.Unmarshal([]byte(val), &data); err == nil {
		// Hot-path terminal-hit logging is intentionally disabled; aggregate outcomes remain.
		// utils.Debug(fmt.Sprintf("[redis]: %s exists. TransactionId: %s, ErrorMessage: %s", redisKey, data.TransactionId, data.ErrorMessage))
		return true, data.TransactionId, data.ErrorMessage, nil
	}

	// Fallback to old format (single string value)
	// If it's not JSON, treat it as the old format where everything was stored as transactionId
	// utils.Debug(fmt.Sprintf("[redis]: %s exists. TransactionId: %s", redisKey, val))
	return true, val, "", nil
}

// 1. Create a field (mobile_channel) inside CommIdempotentKey with blank value
// Returns error if key already exists (HSetNX returns false)
func SetMobileChannelKey(RDB *redis.Client, commIdempotentKey, redisKey string) error {
	ctx := context.Background()
	created, err := RDB.HSetNX(ctx, commIdempotentKey, redisKey, "").Result()
	if err != nil {
		utils.Error(fmt.Errorf("failed to set key %s in redis: %v", redisKey, err))
		return err
	}
	if !created {
		utils.Info(fmt.Sprintf("Key %s already exists in hash %s", redisKey, commIdempotentKey))
		return fmt.Errorf("key %s already exists in redis", redisKey)
	}
	// Hot-path claim success logging is intentionally disabled; claim failures remain visible.
	// utils.Info(fmt.Sprintf("Key %s created in hash %s with blank value", redisKey, commIdempotentKey))
	return nil
}

// ReclaimBlankMobileChannelKey deletes a hash field only when it is still an
// orphan blank claim (empty string or JSON with no transactionId/errorMessage).
// Used for EventId-keyed marketing sends so a crash after HSetNX does not
// permanently block retries. Returns true when the field was deleted.
func ReclaimBlankMobileChannelKey(RDB *redis.Client, commIdempotentKey, redisKey string) (bool, error) {
	ctx := context.Background()
	const script = `
local val = redis.call('HGET', KEYS[1], ARGV[1])
if val == false then
  return 0
end
if val == '' then
  return redis.call('HDEL', KEYS[1], ARGV[1])
end
-- Non-JSON non-empty values are legacy transactionId strings; keep them.
if string.sub(val, 1, 1) ~= '{' then
  return 0
end
-- Keep keys that already recorded a provider/error outcome.
if string.match(val, '"transactionId"%s*:%s*"[^"]+"') then
  return 0
end
if string.match(val, '"errorMessage"%s*:%s*"[^"]+"') then
  return 0
end
return redis.call('HDEL', KEYS[1], ARGV[1])
`
	result, err := RDB.Eval(ctx, script, []string{commIdempotentKey}, redisKey).Int()
	if err != nil {
		return false, fmt.Errorf("failed to reclaim blank redis key %s: %w", redisKey, err)
	}
	if result > 0 {
		utils.Info(fmt.Sprintf("Reclaimed orphan blank redis key %s from hash %s", redisKey, commIdempotentKey))
		return true, nil
	}
	return false, nil
}

const stampClaimIfBlankScript = `
local val = redis.call('HGET', KEYS[1], ARGV[1])
if val == false then
  return -1
end
local blank = false
if val == '' then
  blank = true
elseif string.sub(val, 1, 1) == '{' then
  if not string.match(val, '"transactionId"%s*:%s*"[^"]+"') and not string.match(val, '"errorMessage"%s*:%s*"[^"]+"') then
    blank = true
  end
end
if not blank then
  return 0
end
local marker = ARGV[2]
if string.match(marker, '[^%w_]') then
  return redis.error_reply('stamp marker rejected')
end
redis.call('HSET', KEYS[1], ARGV[1], '{"errorMessage":"' .. marker .. '"}')
return 1
`

const setIvrClaimOutcomeScript = `
local val = redis.call('HGET', KEYS[1], ARGV[1])
if val == false or val == '' then
  return redis.error_reply('ivr claim missing')
end
if not string.match(val, '"errorMessage"%s*:%s*"ivr_attempted"') then
  return redis.error_reply('ivr claim is not attempted')
end
local txn = ARGV[2]
local category = ARGV[3]
if string.match(txn, '["\\%c]') or string.match(category, '["\\%c]') then
  return redis.error_reply('ivr outcome value rejected')
end
local parts = {}
if txn ~= '' then
  parts[#parts + 1] = '"transactionId":"' .. txn .. '"'
end
if category ~= '' then
  parts[#parts + 1] = '"errorMessage":"' .. category .. '"'
end
if #parts == 0 then
  return redis.error_reply('ivr outcome empty')
end
redis.call('HSET', KEYS[1], ARGV[1], '{' .. table.concat(parts, ',') .. '}')
return 1
`

// StampIvrClaimIfBlank writes errorMessage only when the field exists and is
// still blank. It does not create a missing field.
// 1 means the stamp landed, 0 means the field is already marked, -1 means absent.
// A Redis error is ambiguous and is not a successful stamp.
func StampIvrClaimIfBlank(RDB *redis.Client, commIdempotentKey, redisKey, marker string) (int, error) {
	return StampClaimIfBlank(RDB, commIdempotentKey, redisKey, marker)
}

// StampClaimIfBlank marks the provider attempt before a request can leave the SDK.
func StampClaimIfBlank(RDB *redis.Client, commIdempotentKey, redisKey, marker string) (int, error) {
	if RDB == nil {
		return 0, fmt.Errorf("redis client is nil")
	}

	ctx := context.Background()
	result, err := RDB.Eval(ctx, stampClaimIfBlankScript, []string{commIdempotentKey}, redisKey, marker).Int()
	if err != nil {
		return 0, fmt.Errorf("claim stamp failed: %w", err)
	}

	return result, nil
}

// ReleaseStampedClaim deletes the field only while it still contains this marker.
func ReleaseStampedClaim(rdb *redis.Client, hash, field, marker string) (bool, error) {
	const script = `
if redis.call('HGET', KEYS[1], ARGV[1]) == ARGV[2] then
  return redis.call('HDEL', KEYS[1], ARGV[1])
end
return 0
`
	raw, err := json.Marshal(map[string]string{"errorMessage": marker})
	if err != nil {
		return false, err
	}
	released, err := rdb.Eval(context.Background(), script, []string{hash}, field, raw).Int()
	return released == 1, err
}

// SetIvrClaimOutcome updates a field only while errorMessage is still
// ivr_attempted. An empty category with a transaction id clears the marker.
// A missing field or a different marker is left unchanged and returned as an error.
func SetIvrClaimOutcome(RDB *redis.Client, commIdempotentKey, redisKey, transactionID, category string) error {
	if transactionID == "" && category == "" {
		return fmt.Errorf("ivr outcome empty")
	}

	if !ivrClaimLiteral(transactionID) || !ivrClaimLiteral(category) {
		return fmt.Errorf("ivr outcome value rejected")
	}
	if RDB == nil {
		return fmt.Errorf("redis client is nil")
	}

	ctx := context.Background()
	if err := RDB.Eval(ctx, setIvrClaimOutcomeScript, []string{commIdempotentKey}, redisKey, transactionID, category).Err(); err != nil {
		return fmt.Errorf("ivr outcome update failed: %w", err)
	}

	return nil
}

func ivrClaimLiteral(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == '"' || value[i] == '\\' {
			return false
		}
	}
	return true
}

// 2. Update the value (e.g. responseId) for an existing mobile_channel key
// This function is kept for backward compatibility
func UpdateMobileChannelValue(RDB *redis.Client, commIdempotentKey, redisKey, responseId string) error {
	ctx := context.Background()
	err := RDB.HSet(ctx, commIdempotentKey, redisKey, responseId).Err()
	if err != nil {
		utils.Error(fmt.Errorf("failed to update value for key %s in redis: %v", redisKey, err))
		return err
	}
	// Hot-path terminal update logging is intentionally disabled; failures remain visible.
	// utils.Info(fmt.Sprintf("Key %s in hash %s updated with value %s", redisKey, commIdempotentKey, responseId))
	return nil
}

// UpdateTransactionId updates the transactionId for an existing mobile_channel key
func UpdateTransactionId(RDB *redis.Client, commIdempotentKey, redisKey, transactionId string) error {
	ctx := context.Background()
	data, err := getMobileChannelRedisData(ctx, RDB, commIdempotentKey, redisKey)
	if err != nil {
		return err
	}
	data.TransactionId = transactionId
	jsonData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("failed to marshal data: %v", err)
	}
	return RDB.HSet(ctx, commIdempotentKey, redisKey, string(jsonData)).Err()
}

// SealTerminalResult extends the existing terminal JSON without changing the
// hash key, field identity, or lifecycle. Legacy scalar values are decoded as
// transactionId by getMobileChannelRedisData and become JSON on the first seal.
func SealTerminalResult(RDB *redis.Client, commIdempotentKey, redisKey, transactionID, providerMessageID, outcome, errorMessage string, hitAt time.Time) error {
	if hitAt.IsZero() {
		return fmt.Errorf("terminal HitAt is required")
	}

	ctx := context.Background()
	data, err := getMobileChannelRedisData(ctx, RDB, commIdempotentKey, redisKey)
	if err != nil {
		return err
	}

	data.TransactionId = strings.TrimSpace(transactionID)
	data.ProviderMessageID = strings.TrimSpace(providerMessageID)
	if data.ProviderMessageID == "" {
		data.ProviderMessageID = data.TransactionId
	}

	data.HitAt = hitAt.UTC().Format(time.RFC3339Nano)
	data.Outcome = strings.TrimSpace(outcome)
	data.ErrorMessage = strings.TrimSpace(errorMessage)

	jsonData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal terminal result: %w", err)
	}

	if err := RDB.HSet(ctx, commIdempotentKey, redisKey, string(jsonData)).Err(); err != nil {
		return fmt.Errorf("seal terminal result for %s: %w", redisKey, err)
	}

	return nil
}

// GetTerminalResult returns the backward-compatible terminal envelope used by
// asynchronous persistence redelivery. A legacy scalar has no HitAt; the
// persistence lane stamps it when it durably enqueues the database write.
func GetTerminalResult(RDB *redis.Client, commIdempotentKey, redisKey string) (redisModels.MobileChannelRedisData, error) {
	return getMobileChannelRedisData(context.Background(), RDB, commIdempotentKey, redisKey)
}

// GetTerminalResults reads a batch of claim fields with one Redis round trip.
// Missing fields return zero-value envelopes, matching GetTerminalResult.
func GetTerminalResults(rdb *redis.Client, hash string, fields []string) ([]redisModels.MobileChannelRedisData, error) {
	results := make([]redisModels.MobileChannelRedisData, len(fields))
	if len(fields) == 0 {
		return results, nil
	}
	if rdb == nil {
		return nil, fmt.Errorf("redis client is nil")
	}

	values, err := rdb.HMGet(context.Background(), hash, fields...).Result()
	if err != nil {
		return nil, fmt.Errorf("failed to get terminal results: %w", err)
	}
	for index, value := range values {
		text, ok := value.(string)
		if !ok || text == "" {
			continue
		}
		if err := json.Unmarshal([]byte(text), &results[index]); err != nil {
			results[index].TransactionId = text
		}
	}

	return results, nil
}

const (
	AuditSideInput  = "input"
	AuditSideOutput = "output"
)

func AcquireAuditRepairLock(RDB *redis.Client, hash, field, side, token string, ttl time.Duration) (bool, error) {
	if RDB == nil {
		return false, fmt.Errorf("redis client is nil")
	}

	if strings.TrimSpace(token) == "" || ttl <= 0 {
		return false, fmt.Errorf("audit repair lock token and positive ttl are required")
	}

	key := auditRepairLockKey(hash, field, side)
	return RDB.SetNX(context.Background(), key, token, ttl).Result()
}

func ReleaseAuditRepairLock(RDB *redis.Client, hash, field, side, token string) error {
	if RDB == nil {
		return fmt.Errorf("redis client is nil")
	}

	return releaseAuditRepairLockScript.Run(context.Background(), RDB, []string{auditRepairLockKey(hash, field, side)}, token).Err()
}

func auditRepairLockKey(hash, field, side string) string {
	return fmt.Sprintf("%s:audit-repair:%s:%s", hash, field, strings.ToLower(strings.TrimSpace(side)))
}

var releaseAuditRepairLockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

// AuditSideWritten reports whether the claim already recorded a successful
// Core Input or Output audit insert for this send attempt.
func AuditSideWritten(data redisModels.MobileChannelRedisData, side string) bool {
	switch strings.ToLower(strings.TrimSpace(side)) {
	case AuditSideInput:
		return data.InputAuditWritten
	case AuditSideOutput:
		return data.OutputAuditWritten
	default:
		return false
	}
}

func IsCommAuditSideWritten(RDB *redis.Client, hash, field, side string) (bool, error) {
	if RDB == nil || strings.TrimSpace(field) == "" {
		return false, nil
	}

	data, err := getMobileChannelRedisData(context.Background(), RDB, hash, field)
	if err != nil {
		return false, err
	}

	switch strings.ToLower(strings.TrimSpace(side)) {
	case AuditSideInput:
		return data.CommInputAuditWritten, nil

	case AuditSideOutput:
		return data.CommOutputAuditWritten, nil
	default:
		return false, fmt.Errorf("unsupported audit side %q", side)

	}
}

func MarkCommAuditSideWritten(RDB *redis.Client, hash, field, side string) error {
	if RDB == nil || strings.TrimSpace(field) == "" {
		return nil
	}
	side = strings.ToLower(strings.TrimSpace(side))
	if side != AuditSideInput && side != AuditSideOutput {
		return fmt.Errorf("unsupported audit side %q", side)
	}
	if err := markAuditSideWrittenScript.Run(context.Background(), RDB, []string{hash}, field, "comm_"+side).Err(); err != nil {
		return fmt.Errorf("mark communication audit side %s for %s: %w", side, field, err)
	}
	return nil
}

// IsAuditSideWritten reads the claim and reports whether that audit side landed.
// A nil client or blank field is treated as not written.
func IsAuditSideWritten(RDB *redis.Client, commIdempotentKey, redisKey, side string) (bool, error) {
	if RDB == nil || strings.TrimSpace(redisKey) == "" {
		return false, nil
	}
	data, err := getMobileChannelRedisData(context.Background(), RDB, commIdempotentKey, redisKey)
	if err != nil {
		return false, err
	}
	return AuditSideWritten(data, side), nil
}

// MarkAuditSideWritten sets inputAuditWritten or outputAuditWritten on the
// existing claim JSON without clearing terminal fields. Nil client / blank
// field is a no-op success so callers can treat insert as durable.
func MarkAuditSideWritten(RDB *redis.Client, commIdempotentKey, redisKey, side string) error {
	if RDB == nil || strings.TrimSpace(redisKey) == "" {
		return nil
	}

	side = strings.ToLower(strings.TrimSpace(side))
	if side != AuditSideInput && side != AuditSideOutput {
		return fmt.Errorf("unsupported audit side %q", side)
	}

	if err := markAuditSideWrittenScript.Run(context.Background(), RDB, []string{commIdempotentKey}, redisKey, side).Err(); err != nil {
		return fmt.Errorf("mark audit side %s for %s: %w", side, redisKey, err)
	}
	return nil
}

const markAuditSidesWrittenBatchLua = `
for i = 1, #ARGV, 2 do
  local field = ARGV[i]
  local side = ARGV[i + 1]
  local value = redis.call('HGET', KEYS[1], field)
  local data = {}
  if value then
    local ok, decoded = pcall(cjson.decode, value)
    if ok and type(decoded) == 'table' then
      data = decoded
    elseif ok then
      data.transactionId = tostring(decoded)
    else
      data.transactionId = value
    end
  end
  if side == 'input' then
    data.inputAuditWritten = true
  elseif side == 'output' then
    data.outputAuditWritten = true
  else
    return redis.error_reply('unsupported audit side ' .. side)
  end
  redis.call('HSET', KEYS[1], field, cjson.encode(data))
end
return #ARGV / 2
`

// MarkAuditSidesWrittenBatch atomically applies the audit markers for one SQL
// table batch with a single Redis round trip. Args are field/side pairs.
func MarkAuditSidesWrittenBatch(rdb *redis.Client, hash string, fields, sides []string) error {
	if len(fields) != len(sides) {
		return fmt.Errorf("audit marker fields and sides must have the same length")
	}
	if len(fields) == 0 {
		return nil
	}
	if rdb == nil {
		return fmt.Errorf("redis client is nil")
	}
	args := make([]interface{}, 0, len(fields)*2)
	for index, field := range fields {
		if strings.TrimSpace(field) == "" {
			continue
		}
		side := strings.ToLower(strings.TrimSpace(sides[index]))
		if side != AuditSideInput && side != AuditSideOutput {
			return fmt.Errorf("unsupported audit side %q", sides[index])
		}
		args = append(args, field, side)
	}
	if len(args) == 0 {
		return nil
	}
	if err := rdb.Eval(context.Background(), markAuditSidesWrittenBatchLua, []string{hash}, args...).Err(); err != nil {
		return fmt.Errorf("mark audit sides written batch: %w", err)
	}
	return nil
}

// A Lua update preserves the other audit-side flag when input and output
// writers mark the same claim concurrently. Redis executes this atomically.
var markAuditSideWrittenScript = redis.NewScript(`
local value = redis.call('HGET', KEYS[1], ARGV[1])
local data = {}
if value then
  local ok, decoded = pcall(cjson.decode, value)
  if ok and type(decoded) == 'table' then
    data = decoded
  elseif ok then
    data.transactionId = tostring(decoded)
  else
    data.transactionId = value
  end
end
if ARGV[2] == 'input' then
  data.inputAuditWritten = true
elseif ARGV[2] == 'output' then
  data.outputAuditWritten = true
elseif ARGV[2] == 'comm_input' then
  data.commInputAuditWritten = true
else
  data.commOutputAuditWritten = true
end
redis.call('HSET', KEYS[1], ARGV[1], cjson.encode(data))
return 1
`)

func UpdatePushTransactionID(RDB *redis.Client, commIdempotentKey, redisKey, claimID, transactionId string) error {
	err := updatePushClaim(RDB, commIdempotentKey, redisKey, claimID, func(data *redisModels.MobileChannelRedisData) {
		data.TransactionId = transactionId
	})
	if err != nil {
		utils.Error(fmt.Errorf("failed to update transactionId for key %s in redis: %v", redisKey, err))
	}
	return err
}

func UpdatePushAttemptCount(RDB *redis.Client, commIdempotentKey, redisKey, claimID string, attemptCount int) error {
	if attemptCount < 0 {
		return fmt.Errorf("attempt count cannot be negative")
	}
	return updatePushClaim(RDB, commIdempotentKey, redisKey, claimID, func(data *redisModels.MobileChannelRedisData) {
		data.AttemptCount = attemptCount
	})
}

func UpdatePushErrorMessage(RDB *redis.Client, commIdempotentKey, redisKey, claimID, outcome, errorMessage string) error {
	return updatePushClaim(RDB, commIdempotentKey, redisKey, claimID, func(data *redisModels.MobileChannelRedisData) {
		data.Outcome = outcome
		data.ErrorMessage = errorMessage
	})
}

func RefreshPushClaim(RDB *redis.Client, commIdempotentKey, redisKey, claimID string) error {
	return updatePushClaim(RDB, commIdempotentKey, redisKey, claimID, func(data *redisModels.MobileChannelRedisData) {
		data.ClaimedAtUnix = time.Now().UTC().Unix()
	})
}

// pushClaimFieldSwapAttempts bounds retries when this one field changes between
// the read and the swap. Other fields in the hash do not cause a retry.
const pushClaimFieldSwapAttempts = 8

// swapPushClaimFieldScript replaces one hash field only when it is still the
// value the caller read. Redis WATCH applies to the whole hash key, so a
// claim write for any other mobile aborts it. This script does not.
const swapPushClaimFieldScript = `
local current = redis.call('HGET', KEYS[1], ARGV[1])
if current == false then
  return 0
end
if current ~= ARGV[2] then
  return 0
end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[3])
return 1
`

func updatePushClaim(rdb *redis.Client, hash, field, claimID string, update func(*redisModels.MobileChannelRedisData)) error {
	if rdb == nil {
		return fmt.Errorf("redis client is nil")
	}
	if strings.TrimSpace(claimID) == "" {
		return fmt.Errorf("PUSH claim id is required")
	}
	ctx := context.Background()
	for attempt := 0; attempt < pushClaimFieldSwapAttempts; attempt++ {
		value, err := rdb.HGet(ctx, hash, field).Result()
		if err != nil {
			return err
		}
		var data redisModels.MobileChannelRedisData
		if err := json.Unmarshal([]byte(value), &data); err != nil {
			return fmt.Errorf("invalid PUSH claim: %w", err)
		}
		if data.ClaimID != claimID {
			return fmt.Errorf("PUSH claim is no longer owned")
		}
		// The callback runs again after a same-field conflict. It must assign
		// the desired fields from the struct it is given.
		update(&data)
		jsonData, err := json.Marshal(data)
		if err != nil {
			return fmt.Errorf("failed to marshal PUSH claim: %w", err)
		}
		swapped, err := rdb.Eval(ctx, swapPushClaimFieldScript, []string{hash}, field, value, string(jsonData)).Int()
		if err != nil {
			return err
		}
		if swapped == 1 {
			return nil
		}
	}
	return fmt.Errorf("PUSH claim field changed during update")
}

func getMobileChannelRedisData(ctx context.Context, rdb *redis.Client, hash, field string) (redisModels.MobileChannelRedisData, error) {
	if rdb == nil {
		return redisModels.MobileChannelRedisData{}, fmt.Errorf("redis client is nil")
	}
	value, err := rdb.HGet(ctx, hash, field).Result()
	if err != nil && err != redis.Nil {
		return redisModels.MobileChannelRedisData{}, fmt.Errorf("failed to get existing data for key %s: %v", field, err)
	}
	if value == "" {
		return redisModels.MobileChannelRedisData{}, nil
	}
	var data redisModels.MobileChannelRedisData
	if err := json.Unmarshal([]byte(value), &data); err != nil {
		data.TransactionId = value
	}
	return data, nil
}

// UpdateErrorMessage updates the errorMessage for an existing mobile_channel key
func UpdateErrorMessage(RDB *redis.Client, commIdempotentKey, redisKey, errorMessage string) error {
	ctx := context.Background()
	if RDB == nil {
		return fmt.Errorf("redis client is nil")
	}

	// Get existing data
	val, err := RDB.HGet(ctx, commIdempotentKey, redisKey).Result()
	if err != nil && err != redis.Nil {
		return fmt.Errorf("failed to get existing data for key %s: %v", redisKey, err)
	}

	var data redisModels.MobileChannelRedisData
	if val != "" {
		// Try to parse existing JSON data
		if err := json.Unmarshal([]byte(val), &data); err != nil {
			// If it's not JSON, treat as old format and preserve as transactionId
			data.TransactionId = val
		}
	}

	// Update errorMessage
	data.ErrorMessage = errorMessage

	// Marshal back to JSON
	jsonData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("failed to marshal data: %v", err)
	}

	err = RDB.HSet(ctx, commIdempotentKey, redisKey, string(jsonData)).Err()
	if err != nil {
		utils.Error(fmt.Errorf("failed to update errorMessage for key %s in redis: %v", redisKey, err))
		return err
	}
	// Hot-path success logging is intentionally disabled; failures above remain visible.
	// utils.Info(fmt.Sprintf("Key %s in hash %s updated with errorMessage %s", redisKey, commIdempotentKey, errorMessage))
	return nil
}

// ClaimMarketingCampaignDedupKey atomically claims a campaign-level dedup slot (SET NX, no TTL). Key persists until daily FlushAll.
// WeCredit WA keys look like wecredit_whatsapp_{mobile}; other channels use mobile_client_process_channel.
// Returns true when the key was created, false when it already exists (duplicate).
func ClaimMarketingCampaignDedupKey(rdb *redis.Client, key, value string) (bool, error) {
	if rdb == nil {
		return false, fmt.Errorf("redis client is not initialized")
	}

	key = strings.TrimSpace(key)
	if key == "" {
		return false, fmt.Errorf("campaign dedup key is required")
	}

	ctx := context.Background()
	ok, err := rdb.SetNX(ctx, key, value, 0).Result()

	if err != nil {
		return false, fmt.Errorf("campaign dedup claim: %w", err)
	}

	return ok, nil
}

// ReleaseMarketingCampaignDedupKeyIfValue deletes the key only when it still holds value.
// GET and DEL run in one script so a reclaim between them is not deleted.
func ReleaseMarketingCampaignDedupKeyIfValue(rdb *redis.Client, key, value string) error {
	if rdb == nil {
		return fmt.Errorf("redis client is not initialized")
	}

	key = strings.TrimSpace(key)
	const script = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`
	return rdb.Eval(context.Background(), script, []string{key}, value).Err()
}

// ReleaseMarketingCampaignDedupKey deletes a campaign dedup string key (rollback helper).
func ReleaseMarketingCampaignDedupKey(rdb *redis.Client, key string) error {
	if rdb == nil {
		return fmt.Errorf("redis client is not initialized")
	}

	ctx := context.Background()
	return rdb.Del(ctx, key).Err()
}

// ReleaseMobileChannelHashField removes one field from the idempotency hash (EventId rollback).
func ReleaseMobileChannelHashField(rdb *redis.Client, commIdempotentKey, field string) error {
	if rdb == nil {
		return fmt.Errorf("redis client is not initialized")
	}

	ctx := context.Background()
	return rdb.HDel(ctx, commIdempotentKey, field).Err()
}
