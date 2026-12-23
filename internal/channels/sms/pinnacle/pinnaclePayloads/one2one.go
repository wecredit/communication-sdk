package pinnacleSmsPayload

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	models "github.com/wecredit/communication-sdk/sdk/models"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

const (
	MessageTypeCLICK = "CLICK"
	// DefaultSender is used only when TemplateHeader and TimesSmsApiSender are empty.
	// Production WeCredit Branch templates use WECRLP.
	DefaultSender = "WECRLP"
)

// ResolveSenderMessageEntity picks header/text/entity with VendorAccountsConfig overlay + ENV fallbacks.
// When AccountResolved is true, ENV/global sender and DLT entity are not spliced in.
func ResolveSenderMessageEntity(data extapimodels.SmsRequestBody, cfg models.Config) (sender, message, entityID string, err error) {
	sender = strings.TrimSpace(data.TemplateHeader)
	if sender == "" {
		sender = strings.TrimSpace(data.AccountSenderId)
	}
	if sender == "" && !data.AccountResolved {
		sender = strings.TrimSpace(cfg.TimesSmsApiSender)
	}
	if sender == "" && !data.AccountResolved {
		sender = DefaultSender
	}
	if sender == "" {
		return "", "", "", fmt.Errorf("Pinnacle SMS sender is incomplete for client: %s", data.Client)
	}

	message = strings.TrimSpace(data.TemplateText)
	if message == "" {
		message = strings.TrimSpace(data.Description)
	}
	if message == "" {
		return "", "", "", fmt.Errorf("Pinnacle SMS message text is empty")
	}

	entityID = strings.TrimSpace(data.TemplateEntityId)
	if entityID == "" {
		entityID = strings.TrimSpace(data.AccountDltEntityId)
	}
	if entityID == "" && !data.AccountResolved {
		entityID = strings.TrimSpace(cfg.PinnacleSmsDltEntityId)
	}
	return sender, message, entityID, nil
}

// GetTemplatePayload builds the Pinnacle Console JSON SMS body (no secrets).
// {#var#} substitution is applied once in sms.SendSmsByProcess via templatevars
// before any vendor call. Payload builders must not re-apply.
func GetTemplatePayload(data extapimodels.SmsRequestBody, cfg models.Config) (map[string]interface{}, error) {
	sender, message, entityID, err := ResolveSenderMessageEntity(data, cfg)
	if err != nil {
		return nil, err
	}
	return BuildConsoleJSONPayload(data, sender, message, entityID)
}

// GetGenericTemplatePayload builds the Generic JSONGenericReceiver body.
// accessKey is placed in the JSON as accesskey (VendorAccountsConfig.ApiKey). Do not log it.
func GetGenericTemplatePayload(data extapimodels.SmsRequestBody, cfg models.Config, accessKey string) (map[string]interface{}, error) {
	sender, message, entityID, err := ResolveSenderMessageEntity(data, cfg)
	if err != nil {
		return nil, err
	}
	return BuildGenericJSONPayload(data, accessKey, sender, message, entityID)
}

// BuildGenericJSONPayload builds the transapi Generic One-to-One JSON body.
// dest is 10-digit MSISDN; country is applied via app_country/country_cd (docs).
func BuildGenericJSONPayload(data extapimodels.SmsRequestBody, accessKey, header, message, entityID string) (map[string]interface{}, error) {
	accessKey = strings.TrimSpace(accessKey)
	if accessKey == "" {
		return nil, fmt.Errorf("Pinnacle Generic accesskey is empty")
	}
	dest, err := NormalizeGenericDest(data.Mobile)
	if err != nil {
		return nil, err
	}

	msgItem := map[string]interface{}{
		"dest":        []string{dest},
		"msg":         message,
		"header":      strings.TrimSpace(header),
		"type":        "PM",
		"app_country": "1",
		"country_cd":  "91",
	}
	// QS/Generic link flags (Pinnacle docs): required for URL delivery on CLEARTRUST.
	// Without these, submit can ACCEPTED while the SMS never delivers.
	if messageContainsURL(message) {
		msgItem["url_shortner"] = "1"
		msgItem["urltrack"] = "1"
	}
	if data.DltTemplateId != 0 {
		msgItem["dlt_template_id"] = strconv.FormatInt(data.DltTemplateId, 10)
	}
	if strings.TrimSpace(entityID) != "" {
		msgItem["dlt_entity_id"] = strings.TrimSpace(entityID)
	}
	if uid := sanitizeClientUID(data.CommId); uid != "" {
		msgItem["cust_ref"] = uid
	}
	if base := strings.TrimSpace(data.Base); base != "" {
		msgItem["msg_tag"] = base
		// Trustfin marketing only: per-message campaignname feeds Pinnacle's
		// CampaignName Wise API DLR report. Other clients keep the existing payload.
		if strings.EqualFold(strings.TrimSpace(data.Client), "trustfin") {
			msgItem["campaignname"] = base
		}
	}

	return map[string]interface{}{
		"version":   "1.0",
		"encrypt":   "0",
		"accesskey": accessKey,
		"messages":  []map[string]interface{}{msgItem},
	}, nil
}

// NormalizeGenericDest returns a 10-digit Indian mobile for Generic dest[].
func NormalizeGenericDest(mobile string) (string, error) {
	digits := onlyDigits(mobile)
	switch {
	case len(digits) == 10:
		return digits, nil
	case len(digits) == 12 && strings.HasPrefix(digits, "91"):
		return digits[2:], nil
	case len(digits) == 11 && strings.HasPrefix(digits, "0"):
		return digits[1:], nil
	default:
		return "", fmt.Errorf("invalid mobile for Pinnacle Generic SMS")
	}
}

func messageContainsURL(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "http://") || strings.Contains(lower, "https://")
}

// BuildConsoleJSONPayload builds the Console SMS JSON body for the given resolved fields.
func BuildConsoleJSONPayload(data extapimodels.SmsRequestBody, sender, message, entityID string) (map[string]interface{}, error) {
	number, err := NormalizeMSISDN(data.Mobile)
	if err != nil {
		return nil, err
	}

	msgItem := map[string]interface{}{
		"number": number,
		"text":   message,
	}
	if uid := sanitizeClientUID(data.CommId); uid != "" {
		msgItem["clientuid"] = uid
	}
	// extrares is a Pinnacle report tag; omit when Base is empty so ZapCash/legacy stays unchanged.
	if base := strings.TrimSpace(data.Base); base != "" {
		msgItem["extrares"] = base
		// Per-message campaignname drives Pinnacle's CampaignName Wise API DLR report.
		// Trustfin marketing only, so WeCredit/ZapCash/api-engine Console payloads stay byte-identical.
		if strings.EqualFold(strings.TrimSpace(data.Client), variables.TrustFin) &&
			!strings.EqualFold(strings.TrimSpace(data.Source), "apiengine") {
			msgItem["campaignname"] = base
		}
	}

	payload := map[string]interface{}{
		"sender":      strings.TrimSpace(sender),
		"message":     []map[string]interface{}{msgItem},
		"messagetype": chooseMessageType(message),
	}
	if data.DltTemplateId != 0 {
		payload["dlttempid"] = strconv.FormatInt(data.DltTemplateId, 10)
	}
	if strings.TrimSpace(entityID) != "" {
		payload["dltentityid"] = strings.TrimSpace(entityID)
	}
	return payload, nil
}

func chooseMessageType(message string) string {
	// CLICK enables Pinnacle's vendor URL shortening for English SMS content.
	// DLT URL whitelist (5901 URL_NOT_FOUND) remains a registration concern.
	_ = message
	return MessageTypeCLICK
}

// NormalizeMSISDN returns digits in 91XXXXXXXXXX form when possible.
func NormalizeMSISDN(mobile string) (string, error) {
	digits := onlyDigits(mobile)
	switch {
	case len(digits) == 10:
		return "91" + digits, nil
	case len(digits) == 12 && strings.HasPrefix(digits, "91"):
		return digits, nil
	case len(digits) == 11 && strings.HasPrefix(digits, "0"):
		return "91" + digits[1:], nil
	case len(digits) >= 10 && len(digits) <= 15:
		return digits, nil
	default:
		return "", fmt.Errorf("invalid mobile for Pinnacle SMS")
	}
}

func onlyDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func sanitizeClientUID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}
