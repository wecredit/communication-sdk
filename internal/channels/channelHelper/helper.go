package channelHelper

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/sms/templatevars"
	"github.com/wecredit/communication-sdk/internal/database"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/policy"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// SmsAccountOrEnv returns the inventory account value when a VendorAccountsConfig row
// was applied; otherwise FirstNonEmpty(account, envFallback). Prevents mixing
// inventory URL with ENV keys (or vice versa) after ResolveSmsVendorAccount.
func SmsAccountOrEnv(accountValue, envFallback string, accountResolved bool) string {
	if accountResolved {
		return strings.TrimSpace(accountValue)
	}
	return FirstNonEmpty(accountValue, envFallback)
}

// FirstNonEmpty returns the first non-blank trimmed value, or "".
func FirstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func ConstructTemplateKey(msg sdkModels.CommApiRequestBody) (string, error) {
	stage, err := cache.CanonicalTemplateStage(msg.Stage)
	if err != nil {
		return "", err
	}

	// Match BuildTemplateSnapshot: Process/Channel/Vendor upper, Client as stored
	// after consume ToLower. Wire ProcessName may be mixed/lower case.
	process := strings.ToUpper(strings.TrimSpace(msg.ProcessName))
	client := strings.TrimSpace(msg.Client)
	channel := strings.ToUpper(strings.TrimSpace(msg.Channel))
	vendor := strings.ToUpper(strings.TrimSpace(msg.Vendor))

	return fmt.Sprintf("Process:%s|Stage:%s|Client:%s|Channel:%s|Vendor:%s",
		process, stage, client, channel, vendor), nil
}

// ResolveTemplateData uses TemplateReference lookup for CommMarketingInput dispatch rows;
// legacy nurture journeys continue to resolve by Process+Stage.
func ResolveTemplateData(msg sdkModels.CommApiRequestBody, templateDetails map[string]map[string]interface{}) (map[string]interface{}, string, error) {
	if strings.TrimSpace(msg.TemplateReference) != "" {
		return FetchTemplateDataByReference(msg, templateDetails)
	}
	return FetchTemplateData(msg, templateDetails)
}

const marketingWhatsappDispatchSource = "marketing"

// IsMissingWhatsappTemplateReference reports the fail-closed miss used as the
// only reallocation trigger. Ambiguity and validation errors stay fail-closed.
func IsMissingWhatsappTemplateReference(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no template found for reference:")
}

// ReallocateInactiveMarketingWhatsappRR picks another active WhatsApp template when
// nurture round-robin already stamped TemplateName/AppId and category sync later
// deactivated that name while the message was still queued.
//
// Named campaign TemplateName rows stay fail-closed unless TrustPayloadWhatsappIdentity
// is set. csvfallback is excluded by the Source==marketing check below. Vendor and
// AppId are required and must match so the trusted identity stays valid. Replacement
// TemplateVariables must equal the original template's names and order, and Link
// must match so ButtonLink stays the original CTA. Lowest Id wins so SQS retries
// stay stable. msg is updated to the replacement identity.
func ReallocateInactiveMarketingWhatsappRR(msg *sdkModels.CommApiRequestBody, templateDetails map[string]map[string]interface{}) (map[string]interface{}, string, error) {
	if msg == nil {
		return nil, "", fmt.Errorf("whatsapp rr reallocation requires a message")
	}

	vendor := strings.ToUpper(strings.TrimSpace(msg.Vendor))
	if !msg.TrustPayloadWhatsappIdentity {
		return nil, vendor, fmt.Errorf("whatsapp rr reallocation requires nurture identity trust")
	}
	if !strings.EqualFold(strings.TrimSpace(msg.Source), marketingWhatsappDispatchSource) {
		return nil, vendor, fmt.Errorf("whatsapp rr reallocation is marketing-only")
	}
	if strings.ToUpper(strings.TrimSpace(msg.Channel)) != "WHATSAPP" {
		return nil, vendor, fmt.Errorf("whatsapp rr reallocation requires WHATSAPP channel")
	}

	originalName := strings.TrimSpace(msg.TemplateReference)
	if originalName == "" {
		return nil, vendor, fmt.Errorf("whatsapp rr reallocation requires template reference")
	}
	wantAppID := strings.TrimSpace(msg.AppId)
	if vendor == "" || wantAppID == "" {
		return nil, vendor, fmt.Errorf("whatsapp rr reallocation requires vendor and appId")
	}

	client := strings.ToLower(strings.TrimSpace(msg.Client))
	process := strings.TrimSpace(msg.ProcessName)
	wantVars, wantLink, err := originalWhatsappTemplateIdentity(msg, templateDetails, originalName, vendor, wantAppID)
	if err != nil {
		return nil, vendor, err
	}

	var best map[string]interface{}
	for _, key := range sortedTemplateKeys(templateDetails) {
		val := templateDetails[key]
		if val["IsActive"] != variables.Active {
			continue
		}

		name, _ := val["TemplateName"].(string)
		name = strings.TrimSpace(name)
		if name == "" || strings.EqualFold(name, originalName) {
			continue
		}

		rowClient, _ := val["Client"].(string)
		rowChannel, _ := val["Channel"].(string)
		rowVendor, _ := val["Vendor"].(string)
		rowProcess, _ := val["Process"].(string)
		rowAppID, _ := val["AppId"].(string)
		if !strings.EqualFold(strings.TrimSpace(rowClient), client) ||
			!strings.EqualFold(strings.TrimSpace(rowChannel), "WHATSAPP") ||
			!strings.EqualFold(strings.TrimSpace(rowVendor), vendor) ||
			!strings.EqualFold(strings.TrimSpace(rowProcess), process) ||
			!strings.EqualFold(strings.TrimSpace(rowAppID), wantAppID) {
			continue
		}

		rowVars, _ := val["TemplateVariables"].(string)
		rowLink, _ := val["Link"].(string)
		if normalizeTemplateVariables(rowVars) != wantVars || strings.TrimSpace(rowLink) != wantLink {
			continue
		}
		if best == nil || templateID(val) < templateID(best) {
			best = val
		}
	}

	if best == nil {
		return nil, vendor, fmt.Errorf("no active whatsapp templates for process %s client %s", process, client)
	}

	newName, _ := best["TemplateName"].(string)
	msg.TemplateReference = strings.TrimSpace(newName)
	msg.AppId = wantAppID
	msg.Vendor = vendor
	return best, vendor, nil
}

func originalWhatsappTemplateIdentity(
	msg *sdkModels.CommApiRequestBody,
	templateDetails map[string]map[string]interface{},
	originalName, vendor, appID string,
) (string, string, error) {
	client := strings.ToLower(strings.TrimSpace(msg.Client))
	process := strings.TrimSpace(msg.ProcessName)
	var wantVars, wantLink string
	found := false
	for _, key := range sortedTemplateKeys(templateDetails) {
		val := templateDetails[key]
		name, _ := val["TemplateName"].(string)
		rowClient, _ := val["Client"].(string)
		rowChannel, _ := val["Channel"].(string)
		rowVendor, _ := val["Vendor"].(string)
		rowProcess, _ := val["Process"].(string)
		rowAppID, _ := val["AppId"].(string)
		if !strings.EqualFold(strings.TrimSpace(name), originalName) ||
			!strings.EqualFold(strings.TrimSpace(rowClient), client) ||
			!strings.EqualFold(strings.TrimSpace(rowChannel), "WHATSAPP") ||
			!strings.EqualFold(strings.TrimSpace(rowVendor), vendor) ||
			!strings.EqualFold(strings.TrimSpace(rowProcess), process) ||
			!strings.EqualFold(strings.TrimSpace(rowAppID), appID) {
			continue
		}
		rowVars, _ := val["TemplateVariables"].(string)
		rowLink, _ := val["Link"].(string)
		rowVars = normalizeTemplateVariables(rowVars)
		rowLink = strings.TrimSpace(rowLink)
		if !found {
			wantVars, wantLink, found = rowVars, rowLink, true
			continue
		}
		if rowVars != wantVars || rowLink != wantLink {
			return "", "", fmt.Errorf("ambiguous original whatsapp template identity: %s", originalName)
		}
	}
	if found {
		return wantVars, wantLink, nil
	}

	vars, link, err := database.FetchWhatsappTemplateIdentityByName(msg.Client, process, vendor, appID, originalName)
	if err != nil {
		return "", "", fmt.Errorf("whatsapp rr reallocation original template identity: %w", err)
	}
	return normalizeTemplateVariables(vars), strings.TrimSpace(link), nil
}

func normalizeTemplateVariables(csv string) string {
	csv = strings.TrimSpace(csv)
	if csv == "" {
		return ""
	}
	parts := strings.Split(csv, ",")
	for i, part := range parts {
		parts[i] = strings.TrimSpace(part)
	}
	return strings.Join(parts, ",")
}

// FetchTemplateDataByReference resolves an active template for CommMarketingInput dispatch.
// SMS uses DltTemplateId; RCS/WhatsApp/Email use TemplateName.
func FetchTemplateDataByReference(msg sdkModels.CommApiRequestBody, templateDetails map[string]map[string]interface{}) (map[string]interface{}, string, error) {
	templateRef := strings.TrimSpace(msg.TemplateReference)
	if templateRef == "" {
		return nil, msg.Vendor, fmt.Errorf("template reference is empty")
	}

	client := strings.ToLower(strings.TrimSpace(msg.Client))
	channel := strings.ToUpper(strings.TrimSpace(msg.Channel))
	vendor := strings.ToUpper(strings.TrimSpace(msg.Vendor))
	process := strings.TrimSpace(msg.ProcessName)
	if process == "" {
		return nil, vendor, fmt.Errorf("process name is required for template reference lookup")
	}

	wantAppID := strings.TrimSpace(msg.AppId)

	var matches []map[string]interface{}
	for _, key := range sortedTemplateKeys(templateDetails) {
		val := templateDetails[key]
		if val["IsActive"] != variables.Active {
			continue
		}
		if channel == "SMS" {
			if !templateMatchesSMSReference(val, templateRef) {
				continue
			}
		} else {
			name, _ := val["TemplateName"].(string)
			if !strings.EqualFold(strings.TrimSpace(name), templateRef) {
				continue
			}
		}
		rowClient, _ := val["Client"].(string)
		rowChannel, _ := val["Channel"].(string)
		rowVendor, _ := val["Vendor"].(string)
		rowProcess, _ := val["Process"].(string)
		if !strings.EqualFold(strings.TrimSpace(rowClient), client) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(rowChannel), channel) {
			continue
		}
		if vendor != "" && !strings.EqualFold(strings.TrimSpace(rowVendor), vendor) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(rowProcess), process) {
			continue
		}

		// WA: when payload AppId is set, disambiguate multi-AppId same TemplateName.
		if channel == "WHATSAPP" && wantAppID != "" {
			rowAppID, _ := val["AppId"].(string)
			if !strings.EqualFold(strings.TrimSpace(rowAppID), wantAppID) {
				continue
			}
		}

		matches = append(matches, val)
	}

	switch len(matches) {
	case 0:
		return nil, vendor, fmt.Errorf("no template found for reference: %s, Process: %s, Client: %s, Channel: %s, Vendor: %s",
			templateRef, process, client, channel, vendor)
	case 1:
		resolvedVendor := vendor
		if resolvedVendor == "" {
			if v, ok := matches[0]["Vendor"].(string); ok {
				resolvedVendor = strings.ToUpper(strings.TrimSpace(v))
			}
		}
		return matches[0], resolvedVendor, nil
	default:
		// Multiple active rows are safe when they share one AppId; otherwise the
		// caller must stamp AppId to select the intended WhatsApp account.
		if channel != "WHATSAPP" {
			return lowestTemplateID(matches), vendor, nil
		}

		if wantAppID != "" {
			return lowestTemplateID(matches), vendor, nil
		}

		appIDs := make(map[string]struct{}, len(matches))
		for _, match := range matches {
			appID, _ := match["AppId"].(string)
			appIDs[strings.ToLower(strings.TrimSpace(appID))] = struct{}{}
		}

		if len(appIDs) == 1 {
			return lowestTemplateID(matches), vendor, nil
		}
		return nil, vendor, fmt.Errorf("multiple active templates found for reference: %s, Process: %s, Client: %s, Channel: %s, Vendor: %s",
			templateRef, process, client, channel, vendor)
	}
}

func lowestTemplateID(matches []map[string]interface{}) map[string]interface{} {
	sort.SliceStable(matches, func(i, j int) bool {
		return templateID(matches[i]) < templateID(matches[j])
	})
	return matches[0]
}

func templateID(row map[string]interface{}) int64 {
	switch id := row["Id"].(type) {
	case int:
		return int64(id)
	case int64:
		return id
	case float64:
		return int64(id)
	case string:
		parsed, _ := strconv.ParseInt(id, 10, 64)
		return parsed
	default:
		return 0
	}
}

func sortedTemplateKeys(templates map[string]map[string]interface{}) []string {
	keys := make([]string, 0, len(templates))
	for key := range templates {
		keys = append(keys, key)
	}

	sort.Strings(keys)
	return keys
}

func templateMatchesSMSReference(row map[string]interface{}, templateRef string) bool {
	switch v := row["DltTemplateId"].(type) {
	case int64:
		return strconv.FormatInt(v, 10) == templateRef
	case int:
		return strconv.Itoa(v) == templateRef
	case float64:
		return strconv.FormatInt(int64(v), 10) == templateRef
	case string:
		return strings.TrimSpace(v) == templateRef
	default:
		return false
	}
}

// FetchTemplateData attempts exact key match, then same-vendor stage fallback.
// When the request already has an explicit vendor, cross-vendor fallback is disabled
// so AssignVendor's selection cannot be overwritten by another active template.
func FetchTemplateData(msg sdkModels.CommApiRequestBody, templateDetails map[string]map[string]interface{}) (map[string]interface{}, string, error) {
	key, err := ConstructTemplateKey(msg)
	if err != nil {
		return nil, msg.Vendor, fmt.Errorf("invalid template Stage: %w", err)
	}

	if data, ok := templateDetails[key]; ok && data["IsActive"] == variables.Active {
		return data, msg.Vendor, nil
	}

	if data, ok := firstActiveForPrefix(templateDetails, key); ok {
		return data, msg.Vendor, nil
	}

	if data, ok := stagelessApiEngineTemplate(msg, templateDetails); ok {
		return data, msg.Vendor, nil
	}

	// 2. Stage fallback (same Process, same Client, same Channel, same Vendor, but any sub-stage in same integer part)
	canonicalStage, _ := cache.CanonicalTemplateStage(msg.Stage)
	stageWhole := strings.SplitN(canonicalStage, ".", 2)[0]
	process := strings.ToUpper(strings.TrimSpace(msg.ProcessName))
	client := strings.TrimSpace(msg.Client)
	channel := strings.ToUpper(strings.TrimSpace(msg.Channel))
	vendor := strings.ToUpper(strings.TrimSpace(msg.Vendor))
	stagePrefix := fmt.Sprintf("Process:%s|Stage:%s.", process, stageWhole)

	utils.Debug(fmt.Sprintf(
		"No exact template found for Stage %.2f; Trying stage fallback within stage %s for vendor %s, channel %s...",
		msg.Stage, stageWhole, vendor, channel))

	var stageMatches []map[string]interface{}
	for _, otherKey := range sortedTemplateKeys(templateDetails) {
		val := templateDetails[otherKey]
		if strings.HasPrefix(otherKey, stagePrefix) && val["IsActive"] == variables.Active {
			parts := strings.Split(otherKey, "|")
			if len(parts) >= 5 &&
				parts[2] == "Client:"+client &&
				parts[3] == "Channel:"+channel &&
				parts[4] == "Vendor:"+vendor {
				stageMatches = append(stageMatches, val)
			}
		}
	}
	if len(stageMatches) > 0 {
		return lowestTemplateID(stageMatches), msg.Vendor, nil
	}

	explicitVendor := strings.TrimSpace(msg.Vendor)
	// Explicit vendor (including CreditSea): fail closed — never switch to another vendor's template.
	if explicitVendor != "" || msg.Client == variables.CreditSea {
		return nil, msg.Vendor, fmt.Errorf("no template found for Process: %s, Stage: %.2f, Client: %s, Channel: %s, Vendor: %s",
			msg.ProcessName, msg.Stage, msg.Client, msg.Channel, msg.Vendor)
	}

	// Legacy path only: empty vendor may resolve via any active vendor template for the same process/stage/channel.
	utils.Debug(fmt.Sprintf("No template found for the given Process: %s, Stage: %.2f, Client: %s, Channel: %s; Fetching cross-vendor fallback template",
		msg.ProcessName, msg.Stage, msg.Client, msg.Channel))
	prefix := fmt.Sprintf("Process:%s|Stage:%s|Client:%s|Channel:%s|Vendor:",
		process, canonicalStage, client, channel)
	for _, otherKey := range sortedTemplateKeys(templateDetails) {
		val := templateDetails[otherKey]
		if strings.HasPrefix(otherKey, prefix) && val["IsActive"] == variables.Active {
			parts := strings.Split(otherKey, "|")
			if len(parts) >= 5 {
				vendor := strings.TrimPrefix(parts[4], "Vendor:")
				if IsVendorActive(msg.Client, vendor, msg.Channel) {
					return val, vendor, nil
				}
			}
		}
	}

	return nil, "", fmt.Errorf("no fallback template found for Process: %s, Stage: %.2f, Client: %s, Channel: %s",
		msg.ProcessName, msg.Stage, msg.Client, msg.Channel)
}

// stagelessApiEngineTemplate resolves a NULL-Stage template (cache key "Stage:")
// for stage-less api-engine sends. Scoped to Source=apiengine because other
// stage-0 senders must not pick up NULL-Stage marketing rows.
func stagelessApiEngineTemplate(msg sdkModels.CommApiRequestBody, templates map[string]map[string]interface{}) (map[string]interface{}, bool) {
	if !IsApiEngineSource(msg.Source) || msg.Stage != 0 {
		return nil, false
	}
	key := fmt.Sprintf("Process:%s|Stage:|Client:%s|Channel:%s|Vendor:%s",
		strings.ToUpper(strings.TrimSpace(msg.ProcessName)),
		strings.TrimSpace(msg.Client),
		strings.ToUpper(strings.TrimSpace(msg.Channel)),
		strings.ToUpper(strings.TrimSpace(msg.Vendor)))
	if data, ok := templates[key]; ok && data["IsActive"] == variables.Active {
		return data, true
	}
	return firstActiveForPrefix(templates, key)
}

func firstActiveForPrefix(templates map[string]map[string]interface{}, prefix string) (map[string]interface{}, bool) {
	var matches []map[string]interface{}
	for _, key := range sortedTemplateKeys(templates) {
		if strings.HasPrefix(key, prefix+"|Id:") && templates[key]["IsActive"] == variables.Active {
			matches = append(matches, templates[key])
		}
	}

	if len(matches) == 0 {
		return nil, false
	}
	return lowestTemplateID(matches), true
}

func IsVendorActive(client, vendor, channel string) bool {
	vendors, found := cache.GetCache().GetMappedData(cache.VendorsData)
	if !found {
		utils.Error(fmt.Errorf("vendor data not found in cache"))
		return false
	}

	clientKey := strings.ToLower(strings.TrimSpace(client))
	channelKey := strings.ToUpper(strings.TrimSpace(channel))
	baseKey := fmt.Sprintf("Name:%s|Channel:%s", vendor, channelKey)

	keysToTry := []string{
		fmt.Sprintf("%s|Client:%s", baseKey, clientKey),
	}
	if clientKey != "" && !(channelKey == variables.SMS && IsTrustfinFamily(clientKey)) {
		keysToTry = append(keysToTry, fmt.Sprintf("%s|Client:", baseKey))
	}

	for _, key := range keysToTry {
		if vendorData, ok := vendors[key]; ok {
			if status, ok := vendorData["Status"].(int64); ok && status == variables.Active {
				return true
			}
		}
	}
	return false
}

func clientChannelCacheKey(client, channel string) string {
	return fmt.Sprintf("Name:%s|Channel:%s",
		strings.ToLower(strings.TrimSpace(client)),
		strings.ToUpper(strings.TrimSpace(channel)),
	)
}

func ShouldHitVendor(client, channel string) bool {
	clientDetails, found := cache.GetCache().GetMappedData(cache.ClientsData)
	if !found {
		utils.Error(fmt.Errorf("client details not found in cache"))
		return false
	}
	key := clientChannelCacheKey(client, channel)
	if clientData, ok := clientDetails[key]; ok {
		if status, ok := clientData["ShouldHitVendor"].(int64); ok && status == variables.Active {
			return true
		}
	}
	return false
}

// ShouldHitVendorForSend is ShouldHitVendor gated by COMM_SEND_PAUSE skip-and-drain
// (PauseHit without PauseDrain). HoldQueue (PauseHit+PauseDrain) must be handled
// by the caller before Hit* so SQS is not ACKed — this returns true for hold so
// the shouldHitVendor-off drain path is not taken by mistake.
func ShouldHitVendorForSend(client, channel, vendor string) bool {
	if !ShouldHitVendor(client, channel) {
		return false
	}
	d := EvaluateCommSendPause(client, channel, vendor)
	if d.HoldQueue() {
		return true
	}
	return !d.PauseHit
}

// SendPauseDecision exposes the merged COMM_SEND_PAUSE flags for poll/hold gates.
func SendPauseDecision(client, channel, vendor string) CommSendPauseDecision {
	return EvaluateCommSendPause(client, channel, vendor)
}

func LogTemplateNotFound(msg sdkModels.CommApiRequestBody, err error) {
	utils.Error(fmt.Errorf("template missing for CommId %s: %v", msg.CommId, err))
}

func PopulateWhatsappFields(req *extapimodels.WhatsappRequestBody, data map[string]interface{}) {
	if val, ok := data["TemplateName"].(string); ok {
		req.TemplateName = val
	}
	if val, ok := data["ImageUrl"].(string); ok {
		req.ImageUrl = val
	}
	if val, ok := data["ImageId"].(string); ok {
		req.ImageID = val
	}
	if val, ok := data["Link"].(string); ok {
		req.ButtonLink = val
	}
	if val, ok := data["TemplateVariables"].(string); ok {
		req.TemplateVariables = val
	}
	if val, ok := data["TemplateCategory"].(int64); ok {
		req.TemplateCategory = fmt.Sprintf("%d", val)
	}
	if val, ok := data["AppId"].(string); ok {
		req.AppId = val
	}
	if val, ok := data["LanguageCode"].(string); ok {
		req.LanguageCode = val
	}
	if val, ok := data["CampaignId"].(string); ok {
		req.CampaignId = val
	}
	if val, ok := data["CtaId"].(string); ok {
		req.CtaId = val
	}
	if val, ok := data["WabaNumber"].(string); ok {
		req.WabaNumber = val
	}
}

func PopulateSmsFields(req *extapimodels.SmsRequestBody, data map[string]interface{}) {
	if val, ok := data["TemplateText"].(string); ok {
		req.TemplateText = val
	}
	if val, ok := data["TemplateVariables"].(string); ok {
		req.TemplateVariables = val
	}
	if val, ok := data["DltTemplateId"].(int64); ok {
		req.DltTemplateId = val
	}
	if val, ok := data["TemplateEntityId"].(int64); ok {
		req.TemplateEntityId = strconv.FormatInt(val, 10)
	}
	if val, ok := data["TemplateHeader"].(string); ok {
		req.TemplateHeader = val
	}
	if val, ok := data["TemplateCategory"].(int64); ok {
		req.TemplateCategory = fmt.Sprintf("%d", val)
	}
	// WhatsApp-style: TemplateDetails.Link holds the pattern (may include <mobile>).
	// Prefer TemplateVariables=Link for that slot — not PaymentLink (PaymentLink/SQS paymentLink
	// is reserved for Auth pre_auth overrides). When paymentLink is blank, resolve Link here
	// in communication-sdk only (substitute <mobile>).
	if strings.TrimSpace(req.PaymentLink) == "" {
		if val, ok := data["Link"].(string); ok {
			if link := strings.TrimSpace(val); link != "" {
				req.PaymentLink = templatevars.SubstituteTemplateLinkMobile(link, req.Mobile)
			}
		}
	}
}

func PopulateRcsFields(req *extapimodels.RcsRequestBody, data map[string]interface{}) {
	if val, ok := data["TemplateName"].(string); ok {
		req.TemplateName = val
	}
	if val, ok := data["ImageId"].(string); ok {
		req.AppId = val
	}
	if val, ok := data["TemplateVariables"].(string); ok {
		req.TemplateVariables = val
	}
	if val, ok := data["TemplateCategory"].(int64); ok {
		req.TemplateCategory = fmt.Sprintf("%d", val)
	}
	if val, ok := data["SmsFallbackVariables"].(string); ok {
		req.SmsFallbackVariables = val
	}
}

func PopulateEmailFields(req *extapimodels.EmailRequestBody, data map[string]interface{}) {
	if val, ok := data["TemplateName"].(string); ok {
		req.TemplateId = val
	}
	if val, ok := data["Subject"].(string); ok {
		req.EmailSubject = val
	}
	if val, ok := data["TemplateVariables"].(string); ok {
		req.TemplateVariables = val
	}
	if val, ok := data["FromEmail"].(string); ok {
		req.FromEmail = val
	}
}

// HandleTemplateNotFoundError handles the common template not found error pattern
func HandleTemplateNotFoundError(msg sdkModels.CommApiRequestBody, err error) (bool, map[string]interface{}, error) {
	LogTemplateNotFound(msg, err)
	errorMessage := "template not found for mobile: " + msg.Mobile
	if strings.TrimSpace(msg.TemplateReference) != "" {
		errorMessage += " for template reference: " + strings.TrimSpace(msg.TemplateReference)
	} else {
		errorMessage += " for stage: " + fmt.Sprintf("%.2f", msg.Stage)
	}
	if updateErr := UpdateRedisErrorMessage(msg, errorMessage); updateErr != nil {
		utils.Error(fmt.Errorf("failed to update Redis for template not found: %v", updateErr))
	}

	responseMessage := fmt.Sprintf("No template found for the given Process: %s, Client: %s, Channel: %s and Vendor: %s", msg.ProcessName, msg.Client, msg.Channel, msg.Vendor)
	if strings.TrimSpace(msg.TemplateReference) != "" {
		responseMessage = fmt.Sprintf("No template found for reference: %s, Process: %s, Client: %s, Channel: %s and Vendor: %s",
			strings.TrimSpace(msg.TemplateReference), msg.ProcessName, msg.Client, msg.Channel, msg.Vendor)
	} else {
		responseMessage = fmt.Sprintf("No template found for the given Process: %s, Stage: %.2f, Client: %s, Channel: %s and Vendor: %s",
			msg.ProcessName, msg.Stage, msg.Client, msg.Channel, msg.Vendor)
	}

	dbResponse := map[string]interface{}{
		"CommId":          msg.CommId,
		"Vendor":          msg.Vendor,
		"MobileNumber":    msg.Mobile,
		"IsSent":          false,
		"ResponseMessage": responseMessage,
	}
	return true, dbResponse, nil // message processed but not sent as Template not found
}

// HandleShouldHitVendorOffError handles the common shouldHitVendor is off error pattern
func HandleShouldHitVendorOffError(msg sdkModels.CommApiRequestBody) error {
	errorMessage := fmt.Sprintf("shouldHitVendor is off for mobile: %s and channel: %s", msg.Mobile, msg.Channel)
	return UpdateRedisErrorMessage(msg, errorMessage)
}

// EvaluateZapCashSendCutoff blocks ZapCash vendor hits outside
// [ZAPCASH_SEND_OPEN_HOUR_IST, ZAPCASH_SEND_CUTOFF_HOUR_IST) IST (defaults 08–21).
// Non-ZapCash clients are always allowed. Uses the shared policy IST clock.
func EvaluateZapCashSendCutoff(client string) policy.Decision {
	openHour := policy.ParseZapCashSendOpenHourIST(config.Configs.ZapCashSendOpenHourIST)
	cutoffHour := policy.ParseZapCashSendCutoffHourIST(config.Configs.ZapCashSendCutoffHourIST)
	return policy.EvaluateZapCashSendCutoff(client, policy.Now(), openHour, cutoffHour)
}

// HandleZapCashSendCutoffError seals the Redis claim with the cutoff decision so
// a failed SQS delete cannot re-dial outside the send window.
func HandleZapCashSendCutoffError(msg sdkModels.CommApiRequestBody, decision policy.Decision) error {
	if decision.Allowed() {
		return nil
	}

	return UpdateRedisErrorMessage(msg, decision.ErrorMessage())
}

// ZapCashSendCutoffBlocksVendor is true when ZapCash is outside the IST send window.
// Call after ratelimit.WaitFor so a pre-hour admit cannot hit the provider past the hour.
func ZapCashSendCutoffBlocksVendor(client string) (blocked bool, message string) {
	decision := EvaluateZapCashSendCutoff(client)
	if decision.Allowed() {
		return false, ""
	}
	return true, decision.ErrorMessage()
}
