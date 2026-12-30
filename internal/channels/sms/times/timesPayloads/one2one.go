package timesSmsPayload

import (
	"fmt"
	"strings"

	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	models "github.com/wecredit/communication-sdk/sdk/models"
)

func verifyMobile(mobile string) string {
	if len(mobile) == 10 {
		return mobile
	}
	return ""
}

func GetTemplatePayload(data extapimodels.SmsRequestBody, config models.Config) (map[string]interface{}, error) {
	sender := strings.TrimSpace(data.TemplateHeader)
	if sender == "" {
		sender = strings.TrimSpace(data.AccountSenderId)
	}
	if sender == "" && !data.AccountResolved && channelHelper.IsWeCreditFamily(data.Client) {
		sender = strings.TrimSpace(config.TimesSmsApiSender)
	}
	if sender == "" {
		return nil, fmt.Errorf("Times SMS sender is incomplete for client: %s", data.Client)
	}
	templatePayload := map[string]interface{}{
		"extra": map[string]string{
			"dltContentId": fmt.Sprintf("%d", data.DltTemplateId),
		},
		"message": map[string]string{
			"recipient": fmt.Sprintf("91%s", verifyMobile(data.Mobile)),
			"text":      data.TemplateText,
		},
		"sender":  sender,
		"unicode": "False",
	}
	return templatePayload, nil
}
