package sms

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/internal/channels/sms/outcome"
	pinnacleSms "github.com/wecredit/communication-sdk/internal/channels/sms/pinnacle"
	sinchSms "github.com/wecredit/communication-sdk/internal/channels/sms/sinch"
	"github.com/wecredit/communication-sdk/internal/channels/sms/templatevars"
	timesSms "github.com/wecredit/communication-sdk/internal/channels/sms/times"
	vapioSms "github.com/wecredit/communication-sdk/internal/channels/sms/vapio"
	"github.com/wecredit/communication-sdk/internal/metrics"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	services "github.com/wecredit/communication-sdk/internal/services/dbService"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	smspolicy "github.com/wecredit/communication-sdk/sdk/policy"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// TrustfinVendorAccountMissingMessage is the terminal error when TrustFin
// marketing SMS has no active VendorAccountsConfig row.
const TrustfinVendorAccountMissingMessage = "[VENDOR_ACCOUNT_MISSING] No active VendorAccountsConfig row for trustfin SMS; send refused without ENV credential fallback."

// TrustfinMarketingSMSRequiresVendorAccount is true for TrustFin marketing SMS,
// which must never fall back to WeCredit ENV credentials or sender.
func TrustfinMarketingSMSRequiresVendorAccount(client, source string) bool {
	return strings.EqualFold(strings.TrimSpace(client), variables.TrustFin) &&
		!channelHelper.IsApiEngineSource(source)
}

// SendSmsResult is the consumer-facing result of an SMS provider attempt.
type SendSmsResult struct {
	Processed         bool
	AckSQS            bool
	Accepted          bool
	Outcome           string
	Held              bool // COMM_SEND_PAUSE hold: no vendor hit and caller must not ACK SQS
	ResolvedVendor    string
	ResolvedTemplate  string
	TemplateVariables string
	TransactionID     string
	AccountName       string
	SenderId          string
	DBData            map[string]interface{}
}

// SendSmsByProcess resolves template/vendor, calls the provider, and classifies the outcome.
// Stage/day frequency idempotency remains Redis on the SDK Send path.
// Marketing rows use EventId (marketing-<Id>) as the Redis field so same-mobile
// stage-0 / template-reference sends do not collide. CommId stays WC-<CLIENT>-...
// Durable CommId provider-claim is deferred until a store is approved.
func SendSmsByProcess(msg sdkModels.CommApiRequestBody) (SendSmsResult, error) {
	return SendSmsByProcessWithContext(context.Background(), msg)
}

func SendSmsByProcessWithContext(ctx context.Context, msg sdkModels.CommApiRequestBody) (SendSmsResult, error) {
	return SendSmsWithAttemptGuard(ctx, msg, nil)
}

// SendSmsWithAttemptGuard runs the guard after validation and before the provider request.
func SendSmsWithAttemptGuard(ctx context.Context, msg sdkModels.CommApiRequestBody, beforeAttempt func() error) (SendSmsResult, error) {
	req := smsRequestFromMessage(msg)
	if decision := smspolicy.Evaluate(msg.Source, msg.SourceRowId, msg.Channel, msg.CampaignDate, smspolicy.Now()); !decision.Allowed() {
		return complianceBlockedResult(msg, req, decision)
	}
	if decision := channelHelper.EvaluateZapCashSendCutoff(msg.Client); !decision.Allowed() {
		return zapCashSendCutoffBlockedResult(msg, req, decision)
	}

	templateDetails, found := cache.GetCache().GetMappedData(cache.TemplateDetailsData)
	if !found {
		return SendSmsResult{}, errors.New("template data not found in cache")
	}
	templateData, matchedVendor, err := channelHelper.ResolveTemplateData(msg, templateDetails)
	if err != nil {
		ok, dbData, handleErr := channelHelper.HandleTemplateNotFoundError(msg, err)
		return SendSmsResult{Processed: ok, AckSQS: ok, DBData: dbData}, handleErr
	}

	msg.Vendor = matchedVendor

	req = extapimodels.SmsRequestBody{
		Mobile:                 msg.Mobile,
		Process:                msg.ProcessName,
		Client:                 msg.Client,
		Channel:                msg.Channel,
		CommId:                 msg.CommId,
		Vendor:                 msg.Vendor,
		EmiAmount:              msg.EmiAmount,
		CustomerName:           msg.CustomerName,
		LoanId:                 msg.LoanId,
		ApplicationNumber:      msg.ApplicationNumber,
		DueDate:                msg.DueDate,
		Description:            msg.Description,
		PaymentLink:            msg.PaymentLink,
		TemplateVariableValues: msg.TemplateVariableValues,
		Source:                 msg.Source,
		SourceRowId:            msg.SourceRowId,
		CampaignDate:           msg.CampaignDate,
		Base:                   msg.Base,
	}
	channelHelper.PopulateSmsFields(&req, templateData)
	if acct, ok := channelHelper.ResolveSmsVendorAccount(msg.Client, msg.Source, msg.Channel, msg.Vendor, &req); ok {
		utils.Debug(fmt.Sprintf("SMS VendorAccount resolved inventory=%s vendor=%s account=%s commId=%s",
			channelHelper.InventoryClient(msg.Client, msg.Source), msg.Vendor, acct.AccountName, msg.CommId))
	} else if TrustfinMarketingSMSRequiresVendorAccount(msg.Client, msg.Source) {
		utils.Error(fmt.Errorf("TrustFin SMS VendorAccount missing vendor=%s commId=%s; refusing ENV credential fallback", msg.Vendor, msg.CommId))
		sealErr := channelHelper.SealRedisTerminalResult(msg, "", "", outcome.FailedFinal, TrustfinVendorAccountMissingMessage, time.Now())
		response := extapimodels.SmsResponse{Outcome: outcome.FailedFinal, ResponseMessage: TrustfinVendorAccountMissingMessage}
		result, err := buildSmsResult(msg, req, response)
		if sealErr != nil {
			utils.Error(fmt.Errorf("failed to seal Redis TrustFin SMS vendor-account-missing result: %v", sealErr))
			return result, fmt.Errorf("seal SMS terminal result: %w", sealErr)
		}
		return result, err
	}

	format, _, _, formatErr := templatevars.ClassifyTemplateFormat(req.TemplateText)
	if formatErr != nil {
		utils.Error(fmt.Errorf("SMS template format classification failed for CommId %s: %v", msg.CommId, formatErr))
		response := extapimodels.SmsResponse{Outcome: outcome.FailedFinal, ResponseMessage: fmt.Sprintf("template format validation failed: %v", formatErr)}
		return buildSmsResult(msg, req, response)
	}

	var resolvedText string
	var applyErr error
	switch format {
	case templatevars.TemplateFormatNamed:
		// Named placeholders are client-agnostic (api-engine-trustfin / wecredit family).
		resolvedText, applyErr = templatevars.ApplyNamedTemplateVariables(req)
	case templatevars.TemplateFormatLegacy:
		resolvedText, applyErr = templatevars.ApplyTemplateVariables(req)
	}

	if applyErr != nil {
		utils.Error(fmt.Errorf("SMS template variable substitution failed for CommId %s: %v", msg.CommId, applyErr))
		response := extapimodels.SmsResponse{
			Outcome:         outcome.FailedFinal,
			ResponseMessage: fmt.Sprintf("template variable substitution failed: %v", applyErr),
		}

		return buildSmsResult(msg, req, response)
	}

	if format == templatevars.TemplateFormatNamed || format == templatevars.TemplateFormatLegacy {
		req.TemplateText = resolvedText
	}

	var response extapimodels.SmsResponse
	pause := channelHelper.SendPauseDecision(msg.Client, msg.Channel, msg.Vendor)
	if pause.HoldQueue() {
		utils.Warn(fmt.Sprintf(
			"COMM_SEND_PAUSE hold SMS client=%s channel=%s vendor=%s commId=%s reason=%s",
			msg.Client, msg.Channel, msg.Vendor, msg.CommId, pause.Reason,
		))
		return SendSmsResult{
			Processed:      false,
			AckSQS:         false,
			Held:           true,
			ResolvedVendor: msg.Vendor,
			DBData:         map[string]interface{}{},
		}, nil
	}

	// ShouldHitVendor off drains (ACK). COMM_SEND_PAUSE skip matches that.
	shouldHitVendor := channelHelper.ShouldHitVendorForSend(msg.Client, msg.Channel, msg.Vendor)
	utils.Debug(fmt.Sprintf("Channel: %s CommId: %s, Should hit vendor: %v", msg.Channel, msg.CommId, shouldHitVendor))

	if !shouldHitVendor {
		response.Outcome = outcome.Skipped
		response.ResponseMessage = "shouldHitVendor is off for mobile " + msg.Mobile
		if err := channelHelper.HandleShouldHitVendorOffError(msg); err != nil {
			utils.Error(fmt.Errorf("failed to handle shouldHitVendor off error: %v", err))
		}
		return buildSmsResult(msg, req, response)
	}

	// Re-check immediately before Hit* so template work cannot push a 19:59 admit past the hour.
	// WaitFor inside vendor APIs can still cross the boundary (same rare gap as WeCredit SMS policy).
	if decision := channelHelper.EvaluateZapCashSendCutoff(msg.Client); !decision.Allowed() {
		return zapCashSendCutoffBlockedResult(msg, req, decision)
	}

	if beforeAttempt != nil {
		if err := beforeAttempt(); err != nil {
			return SendSmsResult{}, err
		}
	}

	hitAt := time.Now()
	switch msg.Vendor {
	case variables.TIMES:
		response = timesSms.HitTimesSmsApi(req)
	case variables.SINCH:
		response = sinchSms.HitSinchSmsApi(req)
	case variables.PINNACLE:
		response = pinnacleSms.HitPinnacleApiWithContext(ctx, req)
	case variables.VAPIO:
		response = vapioSms.HitVapioSmsApiWithContext(ctx, req)
	default:
		response.Outcome = outcome.FailedFinal
		response.ResponseMessage = fmt.Sprintf("unsupported SMS vendor: %s", msg.Vendor)
	}

	// If the SMS is a regulated marketing SMS and the result is a compliance failure, then we need to count the compliance response
	complianceBlocked := strings.HasPrefix(response.ResponseMessage, "[WECREDIT_SMS_")
	if complianceBlocked {
		countComplianceResponse(response.ResponseMessage, msg)
	}

	if response.Outcome == "" {
		if response.IsSent {
			response.Outcome = outcome.Submitted
		} else {
			response.Outcome = outcome.Unknown
		}
	}
	response.IsSent = outcome.IsSentDerived(response.Outcome)

	var terminalSealErr error
	if outcome.IsTerminal(response.Outcome) {
		if err := channelHelper.SealRedisTerminalResult(msg, response.TransactionId, response.TransactionId, response.Outcome, response.ResponseMessage, hitAt); err != nil {
			utils.Error(fmt.Errorf("failed to seal Redis SMS terminal result: %v", err))
			terminalSealErr = err
		}
	}

	if response.Outcome == outcome.Submitted {
		utils.Info(fmt.Sprintf("SMS submitted for Process: %s CommId: %s via %s", msg.ProcessName, msg.CommId, msg.Vendor))

		if smspolicy.IsRegulatedMarketingSMS(msg.Source, msg.SourceRowId, msg.Channel) {
			metrics.Count("wecredit_sms_sent_total", msg.Vendor, msg.Client, 1)
		}
	}

	if !complianceBlocked {
		metrics.Count("SmsProviderAttempts", msg.Vendor, msg.Client, 1)
	}
	metrics.Count("SmsProviderOutcome_"+response.Outcome, msg.Vendor, msg.Client, 1)

	result, err := buildSmsResult(msg, req, response)
	if terminalSealErr != nil {
		return result, fmt.Errorf("seal SMS terminal result: %w", terminalSealErr)
	}

	return result, err
}

func smsRequestFromMessage(msg sdkModels.CommApiRequestBody) extapimodels.SmsRequestBody {
	dltTemplateID, _ := strconv.ParseInt(strings.TrimSpace(msg.TemplateReference), 10, 64)
	return extapimodels.SmsRequestBody{
		Mobile:                 msg.Mobile,
		Process:                msg.ProcessName,
		Client:                 msg.Client,
		Channel:                msg.Channel,
		CommId:                 msg.CommId,
		Vendor:                 msg.Vendor,
		DltTemplateId:          dltTemplateID,
		EmiAmount:              msg.EmiAmount,
		CustomerName:           msg.CustomerName,
		LoanId:                 msg.LoanId,
		ApplicationNumber:      msg.ApplicationNumber,
		DueDate:                msg.DueDate,
		Description:            msg.Description,
		PaymentLink:            msg.PaymentLink,
		TemplateVariableValues: msg.TemplateVariableValues,
		Source:                 msg.Source,
		SourceRowId:            msg.SourceRowId,
		CampaignDate:           msg.CampaignDate,
		Base:                   msg.Base,
	}
}

func complianceBlockedResult(msg sdkModels.CommApiRequestBody, req extapimodels.SmsRequestBody, decision smspolicy.Decision) (SendSmsResult, error) {
	response := extapimodels.SmsResponse{
		Outcome:         outcome.FailedFinal,
		ResponseMessage: decision.ErrorMessage(),
	}

	countComplianceDecision(decision, msg)
	utils.Info(fmt.Sprintf("WECREDIT_SMS_COMPLIANCE_BLOCKED sourceRowId=%d eventId=%s commId=%s campaignDate=%s currentIST=%s decision=%s",
		msg.SourceRowId, msg.EventId, msg.CommId, decision.CampaignDate,
		decision.CurrentIST.Format(time.RFC3339), decision.Code))

	return buildSmsResult(msg, req, response)
}

func zapCashSendCutoffBlockedResult(msg sdkModels.CommApiRequestBody, req extapimodels.SmsRequestBody, decision smspolicy.Decision) (SendSmsResult, error) {
	if err := channelHelper.HandleZapCashSendCutoffError(msg, decision); err != nil {
		utils.Error(fmt.Errorf("failed to seal ZapCash SMS send cutoff: %v", err))
	}

	utils.Info(fmt.Sprintf("ZAPCASH_SEND_CUTOFF_BLOCKED channel=SMS commId=%s currentIST=%s decision=%s",
		msg.CommId, decision.CurrentIST.Format(time.RFC3339), decision.Code))

	response := extapimodels.SmsResponse{
		Outcome:         outcome.Skipped,
		ResponseMessage: decision.ErrorMessage(),
	}

	return buildSmsResult(msg, req, response)
}

// TerminalReplayResult reconstructs the durable SMS output for an SQS
// redelivery whose provider result is already stored in Redis. It never calls a
// provider and lets the consumer repair a partially completed audit write.
func TerminalReplayResult(msg sdkModels.CommApiRequestBody, transactionID, errorMessage string) SendSmsResult {
	response := extapimodels.SmsResponse{
		TransactionId:   strings.TrimSpace(transactionID),
		ResponseMessage: strings.TrimSpace(errorMessage),
		Outcome:         outcome.FailedFinal,
	}

	if response.TransactionId != "" {
		response.Outcome = outcome.Submitted
		response.ResponseMessage = ""
	}

	result, _ := buildSmsResult(msg, smsRequestFromMessage(msg), response)
	return result
}

func countComplianceDecision(decision smspolicy.Decision, msg sdkModels.CommApiRequestBody) {
	switch decision.Code {
	case smspolicy.DecisionCutoff:
		metrics.Count("wecredit_sms_cutoff_blocked_total", msg.Vendor, msg.Client, 1)
		metrics.Count("wecredit_sms_retry_blocked_total", msg.Vendor, msg.Client, 1)

	case smspolicy.DecisionExpired:
		metrics.Count("wecredit_sms_expired_total", msg.Vendor, msg.Client, 1)
		metrics.Count("wecredit_sms_retry_blocked_total", msg.Vendor, msg.Client, 1)
	}
}

func countComplianceResponse(message string, msg sdkModels.CommApiRequestBody) {
	currentIST := smspolicy.IST(smspolicy.Now())
	utils.Info(fmt.Sprintf("WECREDIT_SMS_COMPLIANCE_BLOCKED sourceRowId=%d eventId=%s commId=%s campaignDate=%s currentIST=%s",
		msg.SourceRowId, msg.EventId, msg.CommId, msg.CampaignDate, currentIST.Format(time.RFC3339)))

	switch {
	case strings.Contains(message, smspolicy.DecisionCutoff):
		metrics.Count("wecredit_sms_cutoff_blocked_total", msg.Vendor, msg.Client, 1)
		metrics.Count("wecredit_sms_retry_blocked_total", msg.Vendor, msg.Client, 1)

	case strings.Contains(message, smspolicy.DecisionExpired):
		metrics.Count("wecredit_sms_expired_total", msg.Vendor, msg.Client, 1)
		metrics.Count("wecredit_sms_retry_blocked_total", msg.Vendor, msg.Client, 1)
	}
}

func buildSmsResult(msg sdkModels.CommApiRequestBody, req extapimodels.SmsRequestBody, response extapimodels.SmsResponse) (SendSmsResult, error) {
	response.DltTemplateId = req.DltTemplateId
	response.CommId = msg.CommId
	response.Vendor = msg.Vendor
	response.MobileNumber = msg.Mobile
	if response.Outcome == "" {
		response.Outcome = outcome.Unknown
	}
	response.IsSent = outcome.IsSentDerived(response.Outcome)
	if response.ResponseMessage == "" {
		response.ResponseMessage = response.Outcome
	} else if !strings.HasPrefix(response.ResponseMessage, "[") {
		response.ResponseMessage = fmt.Sprintf("[%s] %s", response.Outcome, response.ResponseMessage)
	}

	dbMappedData, err := services.MapIntoDbModel(response)
	if err != nil {
		utils.Error(fmt.Errorf("mapping error: %v", err))
	}
	if dbMappedData == nil {
		dbMappedData = map[string]interface{}{}
	}

	return SendSmsResult{
		Processed:         true,
		AckSQS:            outcome.IsTerminal(response.Outcome),
		Accepted:          response.Outcome == outcome.Submitted,
		Outcome:           response.Outcome,
		ResolvedVendor:    msg.Vendor,
		ResolvedTemplate:  strconv.FormatInt(req.DltTemplateId, 10),
		TemplateVariables: req.TemplateVariables,
		TransactionID:     response.TransactionId,
		AccountName:       req.AccountName,
		// Prefer request senders; fall back to vendor ENV when Hit* uses those (both blank).
		SenderId: smsAuditSender(req, msg.Vendor, msg.Client),
		DBData:   dbMappedData,
	}, nil
}

// smsAuditSender mirrors Times/Sinch/Pinnacle sender selection for api-engine output rows.
func smsAuditSender(req extapimodels.SmsRequestBody, vendor, client string) string {
	if s := channelHelper.FirstNonEmpty(req.TemplateHeader, req.AccountSenderId); s != "" {
		return s
	}
	if req.AccountResolved || TrustfinMarketingSMSRequiresVendorAccount(client, req.Source) {
		return ""
	}
	cfg := config.Configs
	switch strings.ToUpper(strings.TrimSpace(vendor)) {
	case variables.TIMES, variables.PINNACLE:
		return strings.TrimSpace(cfg.TimesSmsApiSender)
	case variables.SINCH:
		if strings.EqualFold(strings.TrimSpace(client), variables.CreditSea) {
			return strings.TrimSpace(cfg.CreditSeaSinchSmsApiSender)
		}
		return strings.TrimSpace(cfg.SinchSmsApiSender)
	default:
		return ""
	}
}
