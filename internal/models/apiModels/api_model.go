package apiModels

import "time"

type WpApiResponseData struct {
	StatusCode int    `json:"statusCode"`
	Status     bool   `json:"status"`
	Message    string `json:"statusMessage"`
	ResponseId string `json:"responseId"`
}

type Vendor struct {
	Id         int        `json:"id"`
	Name       string     `gorm:"column:Name" json:"name" binding:"required"`
	Channel    string     `gorm:"column:Channel" json:"channel" binding:"required"`
	Client     string     `gorm:"column:Client" json:"client" binding:"required"`
	Status     int        `gorm:"column:Status" json:"status"`         // 1 = active, 0 = inactive
	PauseHit   int        `gorm:"column:PauseHit" json:"pauseHit"`     // WEC-132
	PauseDrain int        `gorm:"column:PauseDrain" json:"pauseDrain"` // with PauseHit: hold SQS
	IsHealthy  int        `gorm:"column:IsHealthy" json:"isHealthy" binding:"required"`
	Weight     int        `gorm:"column:Weight" json:"weight" binding:"required"`
	CreatedOn  time.Time  `gorm:"column:CreatedOn" json:"createdOn"`
	UpdatedOn  *time.Time `gorm:"column:UpdatedOn" json:"updatedOn,omitempty"`
}

type Client struct {
	Id                 int        `json:"id"`
	Name               string     `gorm:"column:Name" json:"name"`
	Channel            string     `gorm:"column:Channel" json:"channel"`
	Status             int        `gorm:"column:Status" json:"status"` // 1 = active, 0 = inactive
	RateLimitPerMinute int        `gorm:"column:RateLimitPerMinute" json:"rateLimitPerMinute"`
	ShouldHitVendor    int        `gorm:"column:ShouldHitVendor" json:"shouldHitVendor"`
	PausePoll          int        `gorm:"column:PausePoll" json:"pausePoll"`   // stop ReceiveMessage (WEC-132)
	PauseHit           int        `gorm:"column:PauseHit" json:"pauseHit"`     // skip vendor API
	PauseDrain         int        `gorm:"column:PauseDrain" json:"pauseDrain"` // with PauseHit: hold SQS (no ACK)
	CreatedOn          time.Time  `gorm:"column:CreatedOn" json:"createdOn"`
	UpdatedOn          *time.Time `gorm:"column:UpdatedOn" json:"updatedOn,omitempty"`
}

type Userbasicauth struct {
	Id        int       `json:"Id"`
	Username  string    `gorm:"column:username" json:"username" binding:"required"`
	Password  string    `gorm:"column:password" json:"password" binding:"required"`
	CreatedOn time.Time `gorm:"column:createdOn" json:"createdOn,omitempty"`
}

type Templatedetails struct {
	Id                       int        `json:"id"`
	Client                   string     `gorm:"column:Client" json:"client,omitempty"`
	Channel                  string     `gorm:"column:Channel" json:"channel"`
	Process                  string     `gorm:"column:Process" json:"process"`
	Stage                    *float64   `gorm:"column:Stage" json:"stage"`
	Vendor                   string     `gorm:"column:Vendor" json:"vendor"`
	TemplateName             string     `gorm:"column:TemplateName" json:"templateName" binding:"required"`
	VoiceId                  string     `gorm:"column:VoiceId" json:"voiceId,omitempty"`
	ImageId                  string     `gorm:"column:ImageId" json:"imageId,omitempty"`
	ImageUrl                 string     `gorm:"column:ImageUrl" json:"imageUrl,omitempty"`
	DltTemplateId            int64      `gorm:"column:DltTemplateId" json:"dltTemplateId,omitempty"`
	TemplateEntityId         int64      `gorm:"column:TemplateEntityId" json:"templateEntityId,omitempty"`
	TemplateHeader           string     `gorm:"column:TemplateHeader" json:"templateHeader,omitempty"`
	IsActive                 bool       `gorm:"column:IsActive" json:"isActive"`
	TemplateText             string     `gorm:"column:TemplateText" json:"templateText,omitempty"`
	Link                     string     `gorm:"column:Link" json:"link,omitempty"`
	CreatedOn                time.Time  `gorm:"column:CreatedOn" json:"createdOn"`
	UpdatedOn                *time.Time `gorm:"column:UpdatedOn" json:"updatedOn,omitempty"`
	CreatedBy                string     `gorm:"column:CreatedBy" json:"createdBy,omitempty"`
	UpdatedBy                string     `gorm:"column:UpdatedBy" json:"updatedBy,omitempty"`
	TemplateCategory         int64      `gorm:"column:TemplateCategory" json:"templateCategory,omitempty"`
	TemplateVariables        string     `gorm:"column:TemplateVariables" json:"templateVariables,omitempty"`
	SmsFallbackVariables     string     `gorm:"column:SmsFallbackVariables" json:"smsFallbackVariables,omitempty"`
	Subject                  string     `gorm:"column:Subject" json:"subject,omitempty"`
	FromEmail                string     `gorm:"column:FromEmail" json:"fromEmail,omitempty"`
	AppId                    string     `gorm:"column:AppId" json:"appId,omitempty"`
	ProviderTemplateCategory string     `gorm:"column:ProviderTemplateCategory" json:"providerTemplateCategory,omitempty"`
	LanguageCode             string     `gorm:"column:LanguageCode" json:"languageCode,omitempty"`
	CampaignId               string     `gorm:"column:CampaignId" json:"campaignId,omitempty"`
	CtaId                    string     `gorm:"column:CtaId" json:"ctaId,omitempty"`
	WabaNumber               string     `gorm:"column:WabaNumber" json:"wabaNumber,omitempty"`
	Error                    string     `gorm:"column:Error" json:"error,omitempty"`
	CategoryUpdatedOn        *time.Time `gorm:"column:CategoryUpdatedOn" json:"categoryUpdatedOn,omitempty"`

	CategorySyncDeactivatedOn *time.Time `gorm:"column:CategorySyncDeactivatedOn;->" json:"-"`
}
