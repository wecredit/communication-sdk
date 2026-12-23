package variables

const (
	SINCH    string = "SINCH"
	TIMES    string = "TIMES"
	PINNACLE string = "PINNACLE"
	VAPIO    string = "VAPIO"
	FCM      string = "FCM"
)

const (
	Active   int64 = 1
	Inactive int64 = 0
)

const (
	Delivered int64 = 1
	Failed    int64 = 0
)

const (
	WeCredit  string = "wecredit"
	TrustFin  string = "trustfin"
	CreditSea string = "creditsea"
	ZapCash   string = "zapcash"
)

// TrustFin_Marketing WhatsApp campaign tables (live prefixed names; not ENV-driven).
const (
	TrustfinCommWhatsappMarketingInputTable  string = "dbo.TrustfinCommWhatsappMarketingInput"
	TrustfinCommWhatsappMarketingOutputTable string = "dbo.TrustfinCommWhatsappMarketingOutput"
)

// TrustFin_Marketing SMS campaign tables (mirror WeCredit CommMarketingInput / CommDispatchTracking).
const (
	TrustfinCommMarketingInputTable   string = "dbo.TrustfinCommMarketingInput"
	TrustfinCommDispatchTrackingTable string = "dbo.TrustfinCommDispatchTracking"
)

// Api-engine transactional SMS durable send-result tables (Marketing SQL Server pools).
const (
	ApiEngineWeCreditSMSOutputTable = "dbo.api_engine_wecredit_sms_output"
	ApiEngineTrustfinSMSOutputTable = "dbo.api_engine_trustfin_sms_output"
)

const (
	TransactionalTemplateCategory string = "1"
	PromotionalTemplateCategory   string = "2"
)
