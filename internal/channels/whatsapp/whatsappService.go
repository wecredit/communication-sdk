package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	channelHelper "github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	pinnacleWhatsapp "github.com/wecredit/communication-sdk/internal/channels/whatsapp/pinnacle"
	sinchWhatsapp "github.com/wecredit/communication-sdk/internal/channels/whatsapp/sinch"
	timesWhatsapp "github.com/wecredit/communication-sdk/internal/channels/whatsapp/times"
	"github.com/wecredit/communication-sdk/internal/channels/whatsapp/vendormetrics"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	"github.com/wecredit/communication-sdk/internal/redis"
	services "github.com/wecredit/communication-sdk/internal/services/dbService"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// paymentLinkStages defines which stages should use payment link instead of template button link
// Add new stages here as needed - this is created once at package initialization
var paymentLinkStages = map[int]bool{
	11: true,
	12: true,
	13: true,
	// 6: true,
	// Add more stages here in the future
	// 7: true,
	// 8: true,
}

type SendWhatsappResult struct {
	Processed         bool
	Accepted          bool
	Held              bool // COMM_SEND_PAUSE hold: no vendor hit and caller must not ACK SQS
	ResolvedVendor    string
	ResolvedTemplate  string
	TemplateVariables string
	TransactionID     string
	DBData            map[string]interface{}
}

func SendWpByProcess(msg sdkModels.CommApiRequestBody) (SendWhatsappResult, error) {
	requestBody := extapimodels.WhatsappRequestBody{
		Mobile:                 msg.Mobile,
		Process:                msg.ProcessName,
		Client:                 msg.Client,
		EmiAmount:              msg.EmiAmount,
		CustomerName:           msg.CustomerName,
		LoanId:                 msg.LoanId,
		ApplicationNumber:      msg.ApplicationNumber,
		DueDate:                msg.DueDate,
		Description:            msg.Description,
		TotalPayableAmount:     msg.TotalPayableAmount,
		TodayPayableAmount:     msg.TodayPayableAmount,
		SavingAmount:           msg.SavingAmount,
		BounceCharge:           msg.BounceCharge,
		CommId:                 msg.CommId,
		TemplateVariableValues: msg.TemplateVariableValues,
		DynamicMobile:          msg.DynamicMobile,
	}

	if strings.TrimSpace(requestBody.DynamicMobile) == "" {
		requestBody.DynamicMobile = msg.Mobile
	}

	// Hot-path cache lookup logging is intentionally disabled; cache failures remain visible.
	// utils.Debug("Fetching WHATSAPP process data from cache")
	templateDetails, found := cache.GetCache().GetMappedData(cache.TemplateDetailsData)
	if !found {
		utils.Error(fmt.Errorf("template data not found in cache"))
		return SendWhatsappResult{}, errors.New("template data not found in cache")
	}

	data, matchedVendor, err := channelHelper.ResolveTemplateData(msg, templateDetails)
	if channelHelper.IsMissingWhatsappTemplateReference(err) {
		originalRef := strings.TrimSpace(msg.TemplateReference)
		if replacement, vendor, reallocErr := channelHelper.ReallocateInactiveMarketingWhatsappRR(&msg, templateDetails); reallocErr == nil {
			utils.Info(fmt.Sprintf(
				"WhatsApp RR template reallocated commId=%s process=%s from=%s to=%s appId=%s",
				msg.CommId, msg.ProcessName, originalRef, msg.TemplateReference, msg.AppId,
			))

			data, matchedVendor, err = replacement, vendor, nil
		}
	}

	if err != nil {
		processed, dbData, handleErr := channelHelper.HandleTemplateNotFoundError(msg, err)
		return SendWhatsappResult{Processed: processed, DBData: dbData}, handleErr
	}

	channelHelper.PopulateWhatsappFields(&requestBody, data)
	ApplyWhatsappVendorAppIdPrecedence(&msg, &requestBody, matchedVendor)

	// Handling For Payment Link
	// Check if current stage should use payment link instead of button url
	stageInt := int(msg.Stage)
	if paymentLinkStages[stageInt] && msg.PaymentLink != "" {
		requestBody.ButtonLink = msg.PaymentLink
		utils.Debug(fmt.Sprintf("Using request payment link for WhatsApp stage %d", stageInt))
	}

	var response extapimodels.WhatsappResponse

	pause := channelHelper.SendPauseDecision(msg.Client, msg.Channel, msg.Vendor)
	if pause.HoldQueue() {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold WhatsApp client=%s channel=%s vendor=%s commId=%s reason=%s",
			msg.Client, msg.Channel, msg.Vendor, msg.CommId, pause.Reason,
		))
		return SendWhatsappResult{
			Processed:      false,
			Held:           true,
			ResolvedVendor: msg.Vendor,
			DBData:         map[string]interface{}{},
		}, nil
	}

	// ShouldHitVendor off drains (ACK). COMM_SEND_PAUSE skip (PauseHit without PauseDrain) matches that.
	shouldHitVendor := channelHelper.ShouldHitVendorForSend(msg.Client, msg.Channel, msg.Vendor)
	utils.Debug(fmt.Sprintf("Channel: %s CommId: %s, Should hit vendor: %v", msg.Channel, msg.CommId, shouldHitVendor))

	cutoff := channelHelper.EvaluateZapCashSendCutoff(msg.Client)
	if !cutoff.Allowed() {
		shouldHitVendor = false
		response.ResponseMessage = cutoff.ErrorMessage()
		if err := channelHelper.HandleZapCashSendCutoffError(msg, cutoff); err != nil {
			utils.Error(fmt.Errorf("failed to seal ZapCash WhatsApp send cutoff: %v", err))
		}
	}

	var hitAt time.Time
	if shouldHitVendor {
		// Re-check immediately before vendor Hit* (WaitFor inside vendor APIs can cross the hour).
		if decision := channelHelper.EvaluateZapCashSendCutoff(msg.Client); !decision.Allowed() {
			cutoff = decision
			shouldHitVendor = false
			response.ResponseMessage = decision.ErrorMessage()
			if err := channelHelper.HandleZapCashSendCutoffError(msg, decision); err != nil {
				utils.Error(fmt.Errorf("failed to seal ZapCash WhatsApp send cutoff: %v", err))
			}
		}
	}
	if shouldHitVendor {
		hitAt = time.Now()
		started := hitAt
		switch msg.Vendor {
		case variables.TIMES:
			response = timesWhatsapp.HitTimesWhatsappApi(requestBody)
		case variables.SINCH:
			response = sinchWhatsapp.HitSinchWhatsappApi(requestBody)
		case variables.PINNACLE:
			response = pinnacleWhatsapp.HitPinnacleWhatsappApi(requestBody)
		}

		vendormetrics.Record(msg.Vendor, time.Since(started), response.IsSent)
	}

	// apihit. : successful -> redis

	// unsuccessful -> error

	// delete message then insert in the database.

	// Step 2: Once you have responseId, update the value of transactionId in redis
	var terminalSealErr error
	if !hitAt.IsZero() {
		outcome := "rejected"
		if response.IsSent {
			outcome = "submitted"
		}

		if err := channelHelper.SealRedisTerminalResult(msg, response.TransactionId, response.TransactionId, outcome, response.ResponseMessage, hitAt); err != nil {
			utils.Error(fmt.Errorf("failed to seal Redis WhatsApp terminal result: %v", err))
			terminalSealErr = err
		}
	}

	response.CommId = msg.CommId
	response.TemplateName = requestBody.TemplateName
	response.Vendor = msg.Vendor
	response.MobileNumber = msg.Mobile
	response.PaymentLink = msg.PaymentLink

	dbMappedData, err := services.MapIntoDbModel(response)
	if err != nil {
		utils.Error(fmt.Errorf("error in mapping data into dbModel: %v", err))
	}
	if dbMappedData == nil {
		dbMappedData = map[string]interface{}{}
	}
	// Persist the AppId actually used for send (TemplateDetails, else request overlay).
	if appID := strings.TrimSpace(requestBody.AppId); appID != "" {
		dbMappedData["AppId"] = appID
	}

	result := SendWhatsappResult{
		Processed:         true,
		Accepted:          shouldHitVendor && response.IsSent,
		ResolvedVendor:    msg.Vendor,
		ResolvedTemplate:  requestBody.TemplateName,
		TemplateVariables: requestBody.TemplateVariables,
		TransactionID:     response.TransactionId,
		DBData:            dbMappedData,
	}

	if shouldHitVendor && response.IsSent {
		utils.Info(fmt.Sprintf("WhatsApp sent successfully for Process: %s CommId: %s through %s", msg.ProcessName, msg.CommId, msg.Vendor))
		if msg.Client == variables.CreditSea {
			redis.IncrementCreditSeaCounter(context.Background(), redis.RDB, redis.CreditSeaWhatsappCount)
		}

		if terminalSealErr != nil {
			return result, fmt.Errorf("seal WhatsApp terminal result: %w", terminalSealErr)
		}
		return result, nil
	}

	if !shouldHitVendor {
		if !cutoff.Allowed() {
			dbMappedData["ResponseMessage"] = cutoff.ErrorMessage()
		} else {
			dbMappedData["ResponseMessage"] = "shouldHitVendor is off for mobile " + msg.Mobile
			if err := channelHelper.HandleShouldHitVendorOffError(msg); err != nil {
				utils.Error(fmt.Errorf("failed to handle shouldHitVendor off error: %v", err))
			}
		}
	}

	utils.Info(fmt.Sprintf("WhatsApp not sent for Process: %s on %s through %s as shouldHitVendor is false or response.IsSent is false", msg.ProcessName, msg.Mobile, msg.Vendor))
	if terminalSealErr != nil {
		return result, fmt.Errorf("seal WhatsApp terminal result: %w", terminalSealErr)
	}

	return result, nil // terminal, but not provider-accepted

	// if err := database.InsertData(config.Configs.WhatsappOutputTable, database.DBtech, dbMappedData); err != nil {
	// 	utils.Error(fmt.Errorf("error inserting data into table: %v", err))
	// }
}

// ApplyWhatsappVendorAppIdPrecedence applies Vendor/AppId rules after TemplateDetails populate.
//
// When TrustPayloadWhatsappIdentity is set (nurture blank-TemplateName Redis RR), keep the
// payload Vendor+AppId pair atomically — do not let a later TemplateDetails read split them.
// Otherwise golden path: Vendor = matchedVendor; AppId = TemplateDetails then payload fallback.
func ApplyWhatsappVendorAppIdPrecedence(
	msg *sdkModels.CommApiRequestBody,
	requestBody *extapimodels.WhatsappRequestBody,
	matchedVendor string,
) {
	if msg == nil || requestBody == nil {
		return
	}

	if msg.TrustPayloadWhatsappIdentity {
		if appID := strings.TrimSpace(msg.AppId); appID != "" {
			requestBody.AppId = appID
		}
		return
	}

	msg.Vendor = matchedVendor
	if strings.TrimSpace(requestBody.AppId) == "" {
		requestBody.AppId = strings.TrimSpace(msg.AppId)
	}
}
