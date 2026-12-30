package pinnacleWhatsapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	pinnaclepayloads "github.com/wecredit/communication-sdk/internal/channels/whatsapp/pinnacle/pinnaclePayloads"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	"github.com/wecredit/communication-sdk/internal/ratelimit"
	"github.com/wecredit/communication-sdk/sdk/queue"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// pinnacleAPIResponse is the Pinnacle WA send / error body contract.
type pinnacleAPIResponse struct {
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Data    *struct {
		Details string `json:"details"`
	} `json:"data"`
	Error *struct {
		Message   string `json:"message"`
		ErrorData *struct {
			Details string `json:"details"`
		} `json:"error_data"`
	} `json:"error"`
}

func HitPinnacleWhatsappApi(pinnacleApiModel extapimodels.WhatsappRequestBody) extapimodels.WhatsappResponse {
	var responseBody extapimodels.WhatsappResponse
	responseBody.IsSent = false

	apiUrl, apiKey := resolvePinnacleMessageEndpoint(pinnacleApiModel.Client, pinnacleApiModel.AppId)
	if apiUrl == "" || apiKey == "" {
		responseBody.ResponseMessage = fmt.Sprintf("Pinnacle WhatsApp endpoint or API key is missing for client %s", pinnacleApiModel.Client)
		utils.Error(fmt.Errorf("%s", responseBody.ResponseMessage))
		return responseBody
	}
	if strings.EqualFold(strings.TrimSpace(pinnacleApiModel.Client), variables.WeCredit) &&
		(strings.TrimSpace(pinnacleApiModel.AppId) == "" || strings.TrimSpace(pinnacleApiModel.WabaNumber) == "") {
		responseBody.ResponseMessage = "Pinnacle WhatsApp template AppId or WabaNumber is missing for WeCredit"
		utils.Error(fmt.Errorf("%s", responseBody.ResponseMessage))
		return responseBody
	}

	apiHeader := map[string]string{
		"apikey":       apiKey,
		"Content-Type": "application/json",
	}

	apiPayload, err := GetPinnaclePayload(pinnacleApiModel)
	if err != nil {
		utils.Error(fmt.Errorf("error occured while getting WP payload: %v", err))
		responseBody.ResponseMessage = err.Error()
		return responseBody
	}

	if err := ratelimit.WaitFor(context.Background(), ratelimit.KeyWithChannel(variables.PINNACLE, pinnacleApiModel.Client, "whatsapp")); err != nil {
		responseBody.ResponseMessage = fmt.Sprintf("rate limit wait cancelled: %v", err)
		return responseBody
	}
	if blocked, message := channelHelper.ZapCashSendCutoffBlocksVendor(pinnacleApiModel.Client); blocked {
		responseBody.ResponseMessage = message
		return responseBody
	}

	jsonBytes, _ := json.Marshal(apiPayload)
	responseBody.RawPayload = string(jsonBytes)

	var apiResponse pinnacleAPIResponse
	statusCode, rawBody, err := utils.ApiHitJSON("POST", apiUrl, apiHeader, "", "", apiPayload, variables.ContentTypeJSON, &apiResponse)
	if rawBody != "" {
		responseBody.RawResponse = rawBody
	}
	if err != nil {
		utils.Error(fmt.Errorf("error occured while hitting into Pinnacle Wp API: %v", err))
		if queueErr := queue.SendMessageWithSubject(queue.SQSClient, pinnacleApiModel, config.Configs.AwsErrorQueueUrl, variables.ApiHitsFails, err.Error()); queueErr != nil {
			utils.Error(fmt.Errorf("error sending message to error queue: %v", queueErr))
		}
		responseBody.ResponseMessage = fmt.Sprintf("error occured while hitting into Pinnacle Wp API: %v", err)
		return responseBody
	}

	if statusCode == http.StatusOK {
		responseBody.IsSent = true
		responseBody.ResponseMessage = "Message submitted successfully"
		if len(apiResponse.Messages) > 0 {
			responseBody.TransactionId = strings.TrimSpace(apiResponse.Messages[0].ID)
		}
	} else {
		responseBody.IsSent = false
		responseBody.ResponseMessage = pinnacleWhatsappErrorBodyMessage(apiResponse)
	}

	// lead_id is our CommId — we set it on the outbound payload.
	if leadID := strings.TrimSpace(pinnacleApiModel.CommId); leadID != "" {
		responseBody.ResponseMessage = responseBody.ResponseMessage + " | " + leadID
	}
	return responseBody
}

// resolvePinnacleMessageEndpoint picks URL + API key.
// WeCredit marketing: prefer {PINNACLE_WP_BASE_URL|list base}/{AppId}/messages (hermis parity).
// Full PINNACLE_WP_MESSAGE_API_URL is the override when base+AppId cannot be built.
// ZapCash keeps its dedicated full URL + key.
func resolvePinnacleMessageEndpoint(client, appID string) (apiURL, apiKey string) {
	switch strings.ToLower(strings.TrimSpace(client)) {
	case variables.ZapCash:
		return strings.TrimSpace(config.Configs.PinnacleZapcashWhatsappMessageApiUrl),
			strings.TrimSpace(config.Configs.PinnacleZapcashWhatsappApiKey)
	case variables.WeCredit:
		apiKey = strings.TrimSpace(config.Configs.PinnacleWhatsappApiKey)
	default:
		return "", ""
	}

	appID = strings.TrimSpace(appID)
	base := strings.TrimSpace(config.Configs.PinnacleWhatsappBaseUrl)
	if base == "" {
		base = strings.TrimSpace(config.Configs.PinnacleWhatsappTemplateListBaseUrl)
	}

	if appID != "" && base != "" {
		return strings.TrimRight(base, "/") + "/" + strings.Trim(appID, "/") + "/messages", apiKey
	}

	apiURL = strings.TrimSpace(config.Configs.PinnacleWhatsappMessageApiUrl)
	return apiURL, apiKey
}

// ResolvePinnacleMessageURL is exported for unit tests.
func ResolvePinnacleMessageURL(client, appID string) string {
	u, _ := resolvePinnacleMessageEndpoint(client, appID)
	return u
}

func pinnacleWhatsappErrorBodyMessage(apiResponse pinnacleAPIResponse) string {
	if apiResponse.Error != nil {
		details := ""
		if apiResponse.Error.ErrorData != nil {
			details = apiResponse.Error.ErrorData.Details
		}
		return formatPinnacleMessageAndDetails(apiResponse.Error.Message, details)
	}
	if apiResponse.Status == "failed" {
		details := ""
		if apiResponse.Data != nil {
			details = apiResponse.Data.Details
		}
		return formatPinnacleMessageAndDetails(apiResponse.Message, details)
	}
	return "failed to send message"
}

func formatPinnacleMessageAndDetails(message, details string) string {
	message = strings.TrimSpace(message)
	details = strings.TrimSpace(details)
	if message == "" && details == "" {
		return "failed to send message"
	}
	if details == "" {
		return message
	}
	if message == "" {
		return details
	}
	return fmt.Sprintf("%s, details: %s", message, details)
}

// GetPinnaclePayload mirrors Hermis: "utility" in Process → utility payload; otherwise media
// (marketing / image-header templates). TemplateName substring matching is intentionally not used.
// Exported for unit tests under test/pinnacleWhatsapp.
func GetPinnaclePayload(pinnacleApiModel extapimodels.WhatsappRequestBody) (map[string]interface{}, error) {
	if isUtilityTemplate(pinnacleApiModel) {
		return pinnaclepayloads.GetPinnacleUtilityPayload(pinnacleApiModel), nil
	}
	return pinnaclepayloads.GetPinnacleMediaPayload(pinnacleApiModel), nil
}

// isUtilityTemplate keeps the Hermis process-based routing for ordinary
// clients, while preserving the ZapCash contract: ZapCash sends Process as
// "ZAPCASH", but its approved utility templates are named *_utility_*.
// Without this compatibility check they fall through to the media payload,
// whose default language is en_US instead of the ZapCash utility language en.
func isUtilityTemplate(model extapimodels.WhatsappRequestBody) bool {
	if strings.Contains(strings.ToLower(strings.TrimSpace(model.Process)), "utility") {
		return true
	}

	return strings.EqualFold(strings.TrimSpace(model.Client), variables.ZapCash) &&
		strings.Contains(strings.ToLower(strings.TrimSpace(model.TemplateName)), "_utility_")
}
