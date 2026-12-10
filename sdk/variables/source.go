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

const (
	TransactionalTemplateCategory string = "1"
	PromotionalTemplateCategory   string = "2"
)
