package sdkModels

import (
	"time"

	"gorm.io/gorm"
)

type CommApiRequestBody struct {
	DbClient            *gorm.DB `json:"-" gorm:"-"`
	InputTableName      string   `json:"inputTableName" gorm:"-"`
	CommId              string   `json:"commId" gorm:"CommId"`
	Mobile              string   `json:"mobile" gorm:"Mobile"`
	Email               string   `json:"email" gorm:"-"`
	Channel             string   `json:"channel" gorm:"-"` // Channel used for sending message
	ProcessName         string   `json:"processName" gorm:"ProcessName"`
	Stage               float64  `json:"stage" gorm:"Stage"`
	IsPriority          bool     `json:"isPriority" gorm:"IsPriority"`
	Vendor              string   `json:"vendor" gorm:"-"`                      // vendor who we use to send the message through
	Client              string   `json:"client" gorm:"Client"`                 // User using this sdk
	EmiAmount           string   `json:"emiAmount,omitempty" gorm:"-"`         // variables used in creditsea Template
	CustomerName        string   `json:"customerName,omitempty" gorm:"-"`      // variables used in creditsea, zapcash Template
	LoanId              string   `json:"loanId,omitempty" gorm:"-"`            // variables used in creditsea, zapcash Template
	ApplicationNumber   string   `json:"applicationNumber,omitempty" gorm:"-"` // variables used in creditsea Template
	DueDate             string   `json:"dueDate,omitempty" gorm:"-"`           // variables used in creditsea, zapcash Template
	AzureIdempotencyKey string   `json:"azureIdempotencyKey,omitempty" gorm:"AzureIdempotencyKey"`
	Description         string   `json:"description,omitempty" gorm:"-"`        // variables used in creditsea, zapcash Template
	PaymentLink         string   `json:"paymentLink,omitempty" gorm:"-"`        // payment link for the message
	TotalPayableAmount  string   `json:"totalPayableAmount,omitempty" gorm:"-"` // total payable amount for the message
	TodayPayableAmount  string   `json:"todayPayableAmount,omitempty" gorm:"-"` // today payable amount for the message
	SavingAmount        string   `json:"savingAmount,omitempty" gorm:"-"`       // savings amount for the message
	BounceCharge        string   `json:"bounceCharge,omitempty" gorm:"-"`       // bounce charge for the message
	// PUSH targeting and navigation metadata. ZapCash remains the source of truth for
	// device-token ownership; comm-sdk only uses the supplied tokens for delivery.
	UserId            string            `json:"userId,omitempty" gorm:"-"`
	DeviceTokens      []string          `json:"deviceTokens,omitempty" gorm:"-"`
	NotificationEvent string            `json:"notificationEvent,omitempty" gorm:"-"`
	DeepLink          string            `json:"deepLink,omitempty" gorm:"-"`
	NavigationData    map[string]string `json:"navigationData,omitempty" gorm:"-"`
	// TemplateReference is set only for CommMarketingInput dispatch rows; when present the SDK
	// resolves TemplateDetails by DltTemplateId (SMS) or TemplateName (other channels).
	TemplateReference string `json:"templateReference,omitempty" gorm:"-"`
	// TemplateVariableValues is the positional CSV from CommMarketingInput.VariablesValue.
	// ZapCash/CreditSea/Olyv/SnapIt leave this empty; they already send named fields.
	TemplateVariableValues string `json:"templateVariableValues,omitempty" gorm:"-"`
	// EventId is an optional durable duplicate-prevention identity (e.g. marketing-<rowId>).
	// It is not CommId — CommId stays WC-<CLIENT>-UUID-ts like ZapCash/legacy when empty.
	EventId string `json:"eventId,omitempty" gorm:"-"`
	// Source and SourceRowId identify the CommMarketingInput row for WeCredit SMS single-hop.
	// Poller sets Source=marketing and SourceRowId=CommMarketingInput.Id. ZapCash/legacy leave both empty.
	Source      string `json:"source,omitempty" gorm:"-"`
	SourceRowId int64  `json:"sourceRowId,omitempty" gorm:"-"`

	// CampaignDate is the Asia/Kolkata date portion of CommMarketingInput.ScheduledAt.
	CampaignDate string `json:"campaignDate,omitempty" gorm:"-"`
	// Base is the CommMarketingInput.Base value for Pinnacle SMS reports (extrares).
	// ZapCash/legacy leave this empty; empty values omit extrares on the wire.
	Base string `json:"base,omitempty" gorm:"-"`
	// BatchId / UploadedBy are optional csvfallback audit metadata (omitempty keeps other producers unchanged).
	BatchId    string `json:"batchId,omitempty" gorm:"-"`
	UploadedBy string `json:"uploadedBy,omitempty" gorm:"-"`

	// Hermis-parity marketing WhatsApp fields (optional; empty for lender paths).
	Tag1          string `json:"tag1,omitempty" gorm:"-"`
	Tag2          string `json:"tag2,omitempty" gorm:"-"`
	DynamicMobile string `json:"dynamicMobile,omitempty" gorm:"-"`
	// AppId overlays TemplateDetails.AppId when template AppId is empty (WA marketing).
	AppId string `json:"appId,omitempty" gorm:"-"`
	// TrustPayloadWhatsappIdentity is set by nurture only for blank-TemplateName Redis
	// round-robin. When true, SDK keeps payload Vendor+AppId as an atomic pair and does
	// not let a later TemplateDetails lookup split them. Wire-only; not a DB column.
	TrustPayloadWhatsappIdentity bool `json:"trustPayloadWhatsappIdentity,omitempty" gorm:"-"`
	// ScheduledAt is the input campaign time (hermis Execution_time) for output parity.
	ScheduledAt time.Time `json:"scheduledAt,omitempty" gorm:"-"`

	// Monitoring metadata is omitted for ordinary production payloads so their wire shape is unchanged.
	IsMonitorCopy    bool   `json:"isMonitorCopy,omitempty" gorm:"-"`
	MonitorVariantId string `json:"monitorVariantId,omitempty" gorm:"-"`
	// CollectionSlot is optional so existing producers and consumers keep their
	// current wire shape. Value "afternoon" selects the ZapCash afternoon claim
	// path for RCS/IVR stages 11–13. Slot-mode values (slot-1|2|3) are EventId /
	// audit identity only and use the normal enqueue path.
	CollectionSlot string `json:"collectionSlot,omitempty" gorm:"-"`
	// IsFollowUpMessage is 1 when a WeCredit WhatsApp row is a follow-up and may send
	// after that mobile was already used today. 0 keeps the day-level mobile key.
	IsFollowUpMessage int `json:"isFollowUpMessage,omitempty" gorm:"-"`
}

type CommApiResponseBody struct {
	CommId  string `json:"commId"`
	Success bool   `json:"success"`
	// ReqTimeStamp  string `json:"reqTimeStamp,omitempty"` // After processing
}

type CommApiErrorResponseBody struct {
	StatusCode    int    `json:"statusCode"`
	StatusMessage string `json:"statusMessage,omitempty"`
}
