package models

type Config struct {
	Port         string `envconfig:"API_SERVER_PORT"`
	ConsumerPort string `envconfig:"CONSUMER_SERVER_PORT"`

	// Analytical DB variables
	DbServerAnalytical   string `envconfig:"DB_SERVER_ANALYTICS"`
	DbPortAnalytical     string `envconfig:"DB_PORT_ANALYTICS"`
	DbUserAnalytical     string `envconfig:"DB_USER_ANALYTICS"`
	DbPasswordAnalytical string `envconfig:"DB_PASSWORD_ANALYTICS"`
	DbNameAnalytical     string `envconfig:"DB_NAME_ANALYTICS"`

	// Tech DB variables

	// DbServerTech   string `envconfig:"DB_SERVER_TECH"` // NOT IN USE AS OF NOW
	DbServerTechRead  string `envconfig:"DB_SERVER_TECH_READ"`
	DbServerTechWrite string `envconfig:"DB_SERVER_TECH_WRITE"`
	DbPortTech        string `envconfig:"DB_PORT_TECH"`
	DbUserTech        string `envconfig:"DB_USER_TECH"`
	DbPasswordTech    string `envconfig:"DB_PASSWORD_TECH"`
	DbNameTech        string `envconfig:"DB_NAME_TECH"`
	DbMaxOpenConns    string `envconfig:"DB_MAX_OPEN_CONNS"`
	DbMaxIdleConns    string `envconfig:"DB_MAX_IDLE_CONNS"`
	DbConnMaxLifetime string `envconfig:"DB_CONN_MAX_LIFETIME_MINUTES"`

	// Marketing SQL Server pool. Separate from DB_MAX_OPEN_CONNS because
	// marketing SMS and WhatsApp wait on this pool before SQS delete.
	DbMaxOpenConnsMarketing string `envconfig:"DB_MAX_OPEN_CONNS_MARKETING" default:"50"`
	DbMaxIdleConnsMarketing string `envconfig:"DB_MAX_IDLE_CONNS_MARKETING" default:"25"`

	// Channel Input/Output audit writes. WeCredit and ZapCash stay on unless
	// the value is "false". ZapCash Core writes stay off unless the value is "true".
	CommInputOutputWriteWeCredit string `envconfig:"COMM_INPUT_OUTPUT_WRITE_WECREDIT" default:"true"`
	CommInputOutputWriteZapCash  string `envconfig:"COMM_INPUT_OUTPUT_WRITE_ZAPCASH" default:"true"`
	CommInputOutputWriteTrustfin string `envconfig:"COMM_INPUT_OUTPUT_WRITE_TRUSTFIN" default:"true"`
	ZapCashV1InputOutputWrite    string `envconfig:"ZAPCASH_V1_INPUT_OUTPUT_WRITE" default:"false"`

	// ZapCash v1 Core pool for channel Input/Output audit rows.
	DbServerZapCashV1       string `envconfig:"DB_SERVER_ZAPCASH_V1"`
	DbUserZapCashV1         string `envconfig:"DB_USER_ZAPCASH_V1"`
	DbPasswordZapCashV1     string `envconfig:"DB_PASSWORD_ZAPCASH_V1"`
	DbNameZapCashV1         string `envconfig:"DB_NAME_ZAPCASH_V1" default:"Core"`
	DbMaxOpenConnsZapCashV1 string `envconfig:"DB_MAX_OPEN_CONNS_ZAPCASH_V1" default:"30"`
	DbMaxIdleConnsZapCashV1 string `envconfig:"DB_MAX_IDLE_CONNS_ZAPCASH_V1" default:"15"`

	// Marketing SQL Server (same DB as CommMarketingInput / dbo.CommDispatchTracking).
	DbServerMarketing         string `envconfig:"DB_SERVER_MARKETING"`
	DbPortMarketing           string `envconfig:"DB_PORT_MARKETING"`
	DbUserMarketing           string `envconfig:"DB_USER_MARKETING"`
	DbPasswordMarketing       string `envconfig:"DB_PASSWORD_MARKETING"`
	DbNameMarketing           string `envconfig:"DB_NAME_MARKETING"`
	CommDispatchTrackingTable string `envconfig:"COMM_DISPATCH_TRACKING_TABLE" default:"dbo.CommDispatchTracking"`
	CommMarketingInputTable   string `envconfig:"COMM_MARKETING_INPUT_TABLE_NAME" default:"dbo.CommMarketingInput"`
	// WeCredit WhatsApp marketing tables (Marketing SQL Server). Marketing WA also
	// dual-writes MySQL SdkWhatsappInputTable + WhatsappOutputTable (SMS parity).
	// Lender WhatsApp continues to use MySQL WhatsappOutputTable only.
	// WeCredit WhatsApp marketing tables. Trustfin WA Output uses fixed TrustfinComm* names.
	CommWhatsappMarketingInputTable  string `envconfig:"COMM_WHATSAPP_MARKETING_INPUT_TABLE_NAME" default:"dbo.CommWhatsappMarketingInput"`
	CommWhatsappMarketingOutputTable string `envconfig:"COMM_WHATSAPP_MARKETING_OUTPUT_TABLE_NAME" default:"dbo.CommWhatsappMarketingOutput"`

	// TrustFin Marketing SQL Server (isolated from WeCredit Marketing).
	// When DbNameTrustfinMarketing is set, server/user/password are required (no WC fallback).
	DbServerTrustfinMarketing   string `envconfig:"DB_SERVER_TRUSTFIN_MARKETING"`
	DbPortTrustfinMarketing     string `envconfig:"DB_PORT_TRUSTFIN_MARKETING"`
	DbUserTrustfinMarketing     string `envconfig:"DB_USER_TRUSTFIN_MARKETING"`
	DbPasswordTrustfinMarketing string `envconfig:"DB_PASSWORD_TRUSTFIN_MARKETING"`
	DbNameTrustfinMarketing     string `envconfig:"DB_NAME_TRUSTFIN_MARKETING"`

	// Aws Queue Details
	QueueConnectionString string `envconfig:"AZURE_SERVICEBUS_CONNECTION_STRING"`
	QueueTopicName        string `envconfig:"AZURE_TOPIC_NAME"`
	QueueSubscriptionName string `envconfig:"AZURE_DB_SUBSCRIPTION"`
	BasicAuthApiUrl       string `envconfig:"BASIC_AUTH_API_URL"`

	// AWS Credentials
	AWSRegion string `envconfig:"AWS_REGION"`
	AwsSnsArn string `envconfig:"AWS_COMM_TOPIC_ARN"`
	// WeCredit SMS: prefer SQS-direct (plan A). When set, SDK Send skips SNS for wecredit+SMS.
	AwsWeCreditSmsQueueUrl string `envconfig:"AWS_WECREDIT_SMS_QUEUE_URL"`
	// Api-engine transactional SMS queues (isolated from marketing WeCredit SMS).
	AwsApiEngineWeCreditSmsQueueUrl string `envconfig:"AWS_API_ENGINE_WECREDIT_SMS_QUEUE_URL"`
	AwsApiEngineTrustfinSmsQueueUrl string `envconfig:"AWS_API_ENGINE_TRUSTFIN_SMS_QUEUE_URL"`

	// WeCredit WhatsApp staging queue. Leave unset in production until rate limiting is approved.
	AwsWeCreditWhatsappQueueUrl string `envconfig:"AWS_WECREDIT_WHATSAPP_QUEUE_URL"`
	// WeCredit WhatsApp CSV fallback lane (Marketing bypass; WEC-128). Blank disables CLI publish + consumer poll.
	AwsWeCreditCsvWhatsappQueueUrl string `envconfig:"AWS_WECREDIT_CSV_WHATSAPP_QUEUE_URL"`
	// WeCredit SMS CSV fallback lane (Marketing bypass). Blank disables publish + consumer poll.
	AwsWeCreditCsvSmsQueueUrl string `envconfig:"AWS_WECREDIT_CSV_SMS_QUEUE_URL"`
	// Trustfin WhatsApp and SMS CSV fallback lanes. Blank disables publish + consumer poll.
	AwsTrustfinCsvWhatsappQueueUrl string `envconfig:"AWS_TRUSTFIN_CSV_WHATSAPP_QUEUE_URL"`
	AwsTrustfinCsvSmsQueueUrl      string `envconfig:"AWS_TRUSTFIN_CSV_SMS_QUEUE_URL"`
	// ZapCash CSV fallback lanes (Tech audit only; no Core/CommAudit). Blank disables that lane's publish + consumer poll.
	AwsZapCashCsvWhatsappQueueUrl string `envconfig:"AWS_ZAPCASH_CSV_WHATSAPP_QUEUE_URL"`
	AwsZapCashCsvRcsQueueUrl      string `envconfig:"AWS_ZAPCASH_CSV_RCS_QUEUE_URL"`
	AwsZapCashCsvPushQueueUrl     string `envconfig:"AWS_ZAPCASH_CSV_PUSH_QUEUE_URL"`
	AwsZapCashCsvIvrQueueUrl      string `envconfig:"AWS_ZAPCASH_CSV_IVR_QUEUE_URL"`
	// TrustFin WhatsApp marketing queue (Sinch-only; isolated Marketing DB).
	AwsTrustfinWhatsappQueueUrl string `envconfig:"AWS_TRUSTFIN_WHATSAPP_QUEUE_URL"`
	// TrustFin marketing SMS queue (Pinnacle-only; credentials from VendorAccountsConfig; isolated Marketing DB).
	AwsTrustfinSmsQueueUrl string `envconfig:"AWS_TRUSTFIN_SMS_QUEUE_URL"`
	// Deprecated for WeCredit SMS isolation — kept only as optional SNS fallback if queue URL is empty.
	AwsWeCreditSmsTopicArn string `envconfig:"AWS_WECREDIT_SMS_TOPIC_ARN"`
	AwsQueueUrl            string `envconfig:"AWS_QUEUE_URL"`
	// ZapCash single-hop: legacy shared queue (SMS/email + dual-read drain).
	AwsZapCashQueueUrl string `envconfig:"AWS_ZAPCASH_QUEUE_URL"`
	// Per-channel ZapCash queues isolate WA/RCS/IVR/PUSH admission storms.
	// When set, SDK polls them alongside AWS_ZAPCASH_QUEUE_URL until the shared
	// queue is drained and retired.
	AwsZapCashWhatsappQueueUrl string `envconfig:"AWS_ZAPCASH_WHATSAPP_QUEUE_URL"`
	AwsZapCashRcsQueueUrl      string `envconfig:"AWS_ZAPCASH_RCS_QUEUE_URL"`
	AwsZapCashIvrQueueUrl      string `envconfig:"AWS_ZAPCASH_IVR_QUEUE_URL"`
	AwsZapCashPushQueueUrl     string `envconfig:"AWS_ZAPCASH_PUSH_QUEUE_URL"`
	AwsErrorQueueUrl           string `envconfig:"AWS_COMM_ERROR_QUEUE_URL"`

	// ZapCash monitoring copies ride the existing SNS -> shared SQS path.
	ZapCashMonitoringEnabled  string `envconfig:"ZAPCASH_MONITORING_ENABLED" default:"false"`
	ZapCashMonitorRecipients  string `envconfig:"ZAPCASH_MONITOR_RECIPIENTS"`
	ZapCashMonitorProfileJSON string `envconfig:"ZAPCASH_MONITOR_PROFILE_JSON"`

	// FCMClientConfigJSON maps each PUSH client to its Firebase project and
	// secret-manager-mounted service-account credential file.
	FCMClientConfigJSON string `envconfig:"FCM_CLIENT_CONFIG_JSON"`

	// Redis Credentials
	RedisAddress      string `envconfig:"REDIS_ADDRESS"`
	RedisPassword     string `envconfig:"REDIS_PASSWORD"`
	RedisMapKey       string `envconfig:"REDIS_MAP_KEY"`
	CommIdempotentKey string `envconfig:"COMM_IDEMPOTENT_KEY"`

	// ConfigurationVersion is durable cache state. Redis pub/sub is only the
	// fast notification path; polling this version recovers missed messages.
	Environment                     string `envconfig:"ENVIRONMENT" default:"dev"`
	ConfigurationVersionTable       string `envconfig:"CONFIGURATION_VERSION_TABLE" default:"ConfigurationVersion"`
	CacheVersionPollIntervalSeconds string `envconfig:"CACHE_VERSION_POLL_INTERVAL_SECONDS" default:"90"`
	CacheReloadMinIntervalSeconds   string `envconfig:"CACHE_RELOAD_MIN_INTERVAL_SECONDS" default:"60"`
	CommAdminUsername               string `envconfig:"COMM_ADMIN_USERNAME"`
	CommAdminPassword               string `envconfig:"COMM_ADMIN_PASSWORD"`
	CommSuperAdminRoles             string `envconfig:"COMM_SUPER_ADMIN_ROLES" default:"marketing"`
	CommClientRolePrefix            string `envconfig:"COMM_CLIENT_ROLE_PREFIX" default:"marketing_"`
	CommIdentitySecret              string `envconfig:"COMM_IDENTITY_SECRET"`
	TeamsWeCreditWebhookUrl         string `envconfig:"TEAMS_WECREDIT_WEBHOOK_URL"`
	TeamsTrustfinWebhookUrl         string `envconfig:"TEAMS_TRUSTFIN_WEBHOOK_URL"`
	TeamsZapCashWebhookUrl          string `envconfig:"TEAMS_ZAPCASH_WEBHOOK_URL"`
	TemplateBulkImportMaxRows       string `envconfig:"TEMPLATE_BULK_IMPORT_MAX_ROWS" default:"2000"`
	TemplateBulkImportMaxBytes      string `envconfig:"TEMPLATE_BULK_IMPORT_MAX_BYTES" default:"5242880"`
	// The gateway has a fixed 50-second timeout. Keep this lower so a timed-out
	// transaction can roll back and return a structured response in time.
	TemplateBulkImportTimeoutSeconds string `envconfig:"TEMPLATE_BULK_IMPORT_TIMEOUT_SECONDS" default:"45"`

	CreditSeaWhatsappCurrentCount string `envconfig:"CREDITSEA_WHATSAPP_CURRENT_COUNT"`
	CreditSeaWhatsappMaxCount     string `envconfig:"CREDITSEA_WHATSAPP_MAX_COUNT"`

	// Auth Table Variables
	BasicAuthTableName string `envconfig:"BASIC_AUTH_TABLE"`

	// SDK Tables
	SdkWhatsappInputTable string `envconfig:"SDK_WHATSAPP_INPUT_TABLE"`
	WhatsappOutputTable   string `envconfig:"WHATSAPP_OUTPUT_TABLE"`
	// CsvWhatsappFallbackAuditTable is the Marketing-bypass SoT for Source=csvfallback (WEC-128).
	CsvWhatsappFallbackAuditTable         string `envconfig:"CSV_WHATSAPP_FALLBACK_AUDIT_TABLE" default:"CsvWhatsappFallbackAudit"`
	CsvSmsFallbackAuditTable              string `envconfig:"CSV_SMS_FALLBACK_AUDIT_TABLE" default:"CsvSmsFallbackAudit"`
	CsvTrustfinWhatsappFallbackAuditTable string `envconfig:"CSV_TRUSTFIN_WHATSAPP_FALLBACK_AUDIT_TABLE" default:"CsvTrustfinWhatsappFallbackAudit"`
	CsvTrustfinSmsFallbackAuditTable      string `envconfig:"CSV_TRUSTFIN_SMS_FALLBACK_AUDIT_TABLE" default:"CsvTrustfinSmsFallbackAudit"`
	CsvZapCashFallbackAuditTable          string `envconfig:"CSV_ZAPCASH_FALLBACK_AUDIT_TABLE" default:"CsvZapcashFallbackAudit"`
	// CsvWhatsappFallbackUploadDir is where multipart CSV uploads are stored on the SDK task.
	CsvWhatsappFallbackUploadDir string `envconfig:"CSV_WHATSAPP_FALLBACK_UPLOAD_DIR" default:"/tmp/csv-whatsapp-fallback"`
	// CsvWhatsappFallbackMaxUploadBytes caps multipart upload size (default 100 MiB ≈ 4 lakh rows).
	CsvWhatsappFallbackMaxUploadBytes string `envconfig:"CSV_WHATSAPP_FALLBACK_MAX_UPLOAD_BYTES" default:"104857600"`
	// CsvFallbackS3Bucket is the one private bucket shared by every CSV fallback lane (keys sit under {prefix}{lane}/).
	CsvFallbackS3Bucket string `envconfig:"CSV_FALLBACK_S3_BUCKET"`
	// CsvWhatsappFallbackS3Bucket is the WEC-135 bucket, used only when CSV_FALLBACK_S3_BUCKET is blank.
	CsvWhatsappFallbackS3Bucket string `envconfig:"CSV_WHATSAPP_FALLBACK_S3_BUCKET"`
	// CsvWhatsappFallbackS3Prefix scopes keys (default csvfallback/).
	CsvWhatsappFallbackS3Prefix string `envconfig:"CSV_WHATSAPP_FALLBACK_S3_PREFIX" default:"csvfallback/"`

	SdkRcsInputTable string `envconfig:"SDK_RCS_INPUT_TABLE" default:"RcsInputAuditTable"`
	RcsOutputTable   string `envconfig:"RCS_OUTPUT_TABLE"`

	SdkIvrInputTable string `envconfig:"SDK_IVR_INPUT_TABLE" default:"IvrInputAuditTable"`
	IvrOutputTable   string `envconfig:"IVR_OUTPUT_TABLE" default:"IvrOutputTable"`

	SdkSmsInputTable string `envconfig:"SDK_SMS_INPUT_TABLE"`
	SmsOutputTable   string `envconfig:"SMS_OUTPUT_TABLE"`

	SdkEmailInputTable string `envconfig:"SDK_EMAIL_INPUT_TABLE"`
	EmailOutputTable   string `envconfig:"EMAIL_OUTPUT_TABLE"`

	// PUSH Redis (CommIdempotentKey) is the claim/dedupe authority.
	// These tables are audit-only and must be provisioned before PUSH delivery is enabled.
	PushInputAuditTable string `envconfig:"PUSH_INPUT_AUDIT_TABLE" default:"PushInputAuditTable"`
	PushOutputTable     string `envconfig:"PUSH_OUTPUT_TABLE" default:"PushOutputTable"`

	VendorTable          string `envconfig:"VENDORS_TABLE"`
	ClientsTable         string `envconfig:"CLIENTS_TABLE"`
	TemplateDetailsTable string `envconfig:"TEMPLATE_TABLE"`
	// VendorAccountsTable is Communication.VendorAccountsConfig (Client×Channel×Vendor×Account).
	// Blank skips cache load; Hit* keeps ENV fallback.
	VendorAccountsTable string `envconfig:"VENDOR_ACCOUNTS_TABLE" default:"VendorAccountsConfig"`
	// Api-engine SMS durable output into Marketing / TrustFin_Marketing. "false" disables inserts.
	ApiEngineSmsOutputWrite string `envconfig:"APIENGINE_SMS_OUTPUT_WRITE" default:"true"`
	LenderStagesTable       string `envconfig:"LENDER_STAGES_TABLE_NAME" default:"LendersStages"`
	TemplateStageTable      string `envconfig:"TEMPLATE_STAGE_TABLE_NAME" default:"TemplateStage"`

	CommAuditTable string `envconfig:"COMM_AUDIT_TABLE"`

	// RCS Tables
	RcsTemplateAppIdTable string `envconfig:"RCS_TEMPLATE_APP_ID_TABLE"`

	// Sinch API Variables
	SinchWhatsappTokenApiUrl   string `envconfig:"SINCH_GENERATE_TOKEN_API_URL"`
	SinchWhatsappMessageApiUrl string `envconfig:"SINCH_SEND_WHATSAPP_MESSAGE_API_URL"`
	SinchWhatsappGrantType     string `envconfig:"SINCH_API_GRANT_TYPE"`
	SinchWhatsappClientId      string `envconfig:"SINCH_API_CLIENT_ID"`
	SinchWhatsappUserName      string `envconfig:"SINCH_API_USERNAME"`
	SinchWhatsappPassword      string `envconfig:"SINCH_API_PASSWORD"`
	SinchWhatsappCallbackURL   string `envconfig:"SINCH_WP_CALLBACK_URL"`
	SinchRcsApiUrl             string `envconfig:"SINCH_RCS_API_URL"`
	// WhatsappTemplateSyncEnabled gates SDK Times/Pinnacle category sync cron body.
	WhatsappTemplateSyncEnabled string `envconfig:"WHATSAPP_TEMPLATE_SYNC_ENABLED" default:"false"`
	// WhatsappTemplateHealthEnabled gates the health API, category-sync flags, and Teams alerts. Enable after the health DDL is applied.
	WhatsappTemplateHealthEnabled string `envconfig:"WHATSAPP_TEMPLATE_HEALTH_ENABLED" default:"false"`
	// WhatsappTemplateSyncAllowSingleHostFallback UAT-only: if true and AppConfig
	// WHATSAPP_VENDOR_BASE_URLS is empty/missing, fall back to single env host +
	// TemplateDetails AppIds. Must be unset/false in prod.
	WhatsappTemplateSyncAllowSingleHostFallback string `envconfig:"WHATSAPP_TEMPLATE_SYNC_ALLOW_SINGLE_HOST_FALLBACK" default:"false"`
	// AppConfigTableName Communication MySQL key/value table (panel list + nurture knobs).
	AppConfigTableName string `envconfig:"APP_CONFIG_TABLE_NAME" default:"AppConfig"`
	// TimesWpTemplateListBaseUrl optional origin for Times template get-list (defaults to host of TIMES_WP_API_URL).
	TimesWpTemplateListBaseUrl string `envconfig:"TIMES_WP_TEMPLATE_LIST_BASE_URL"`
	// TimesWpTemplateListEndpoint path appended to base (default /wa/v1/templates/get-list).
	TimesWpTemplateListEndpoint string `envconfig:"TIMES_WP_TEMPLATE_LIST_ENDPOINT" default:"/wa/v1/templates/get-list"`
	// TimesWpTemplateListTimeoutSeconds is the Times get-list HTTP timeout. Raise it when a panel is slow.
	TimesWpTemplateListTimeoutSeconds string `envconfig:"TIMES_WP_TEMPLATE_LIST_TIMEOUT_SECONDS" default:"60"`
	// PinnacleWhatsappTemplateListBaseUrl is the Graph-style base for GET {base}/{appId}/message_templates
	// and preferred send path {base}/{appId}/messages when AppId is set.
	PinnacleWhatsappTemplateListBaseUrl string `envconfig:"PINNACLE_WP_TEMPLATE_LIST_BASE_URL"`
	// PinnacleWhatsappBaseUrl optional alias for send URL construction (falls back to list base).
	PinnacleWhatsappBaseUrl string `envconfig:"PINNACLE_WP_BASE_URL"`
	// PinnacleWhatsappApiKey used for WeCredit marketing Pinnacle (falls back to ZapCash key).
	PinnacleWhatsappApiKey string `envconfig:"PINNACLE_WP_API_KEY"`
	// PinnacleWhatsappMessageApiUrl full send URL override when base+AppId path not used.
	PinnacleWhatsappMessageApiUrl string `envconfig:"PINNACLE_WP_MESSAGE_API_URL"`

	// Sinch Whatsapp CreditSea  Variables
	CreditSeaSinchWhatsappUsername string `envconfig:"SINCH_CREDITSEA_API_USERNAME"`
	CreditSeaSinchWhatsappPassword string `envconfig:"SINCH_CREDITSEA_API_PASSWORD"`

	// TrustFin marketing WhatsApp (never falls back to WeCredit Sinch credentials).
	TrustfinSinchWhatsappGrantType string `envconfig:"SINCH_TRUSTFIN_API_GRANT_TYPE"`
	TrustfinSinchWhatsappClientId  string `envconfig:"SINCH_TRUSTFIN_API_CLIENT_ID"`
	TrustfinSinchWhatsappUsername  string `envconfig:"SINCH_TRUSTFIN_API_USERNAME"`
	TrustfinSinchWhatsappPassword  string `envconfig:"SINCH_TRUSTFIN_API_PASSWORD"`

	// Times API Details
	TimesWpApiUrl   string `envconfig:"TIMES_WP_API_URL"`
	TimesWpAPIToken string `envconfig:"TIMES_WP_API_TOKEN"`
	// TimesWpApiMode selects the Times WhatsApp send API. sync keeps TIMES_WP_API_URL.
	// async posts to TIMES_WP_ASYNC_API_URL. One mode per process.
	TimesWpApiMode string `envconfig:"TIMES_WP_API_MODE" default:"sync"`
	// TimesWpAsyncApiUrl is required when TIMES_WP_API_MODE=async.
	TimesWpAsyncApiUrl string `envconfig:"TIMES_WP_ASYNC_API_URL"`

	// Times SMS API Variables
	TimesSmsApiUserName  string `envconfig:"TIMES_SMS_API_USERNAME"`
	TimesSmsApiPassword  string `envconfig:"TIMES_SMS_API_PASSWORD"`
	TimesSmsDltContentId string `envconfig:"TIMES_SMS_API_DLTCONTENTID"`
	TimesSmsApiSender    string `envconfig:"TIMES_SMS_API_SENDER"`
	TimesSmsApiUrl       string `envconfig:"TIMES_SMS_API_URL"`

	// Sinch SMS API Variables
	SinchSmsApiAppID     string `envconfig:"SINCH_SMS_API_APP_ID"`
	SinchSmsApiUserName  string `envconfig:"SINCH_SMS_API_USERNAME"`
	SinchSmsApiPassword  string `envconfig:"SINCH_SMS_API_PASSWORD"`
	SinchSmsApiSender    string `envconfig:"SINCH_SMS_API_SENDER"`
	SinchSmsDltContentId string `envconfig:"SINCH_SMS_API_DLTCONTENTID"`
	SinchSmsApiUrl       string `envconfig:"SINCH_SMS_API_URL"`

	// CreditSea Sinch SMS API Variables
	CreditSeaSinchSmsApiAppID      string `envconfig:"CREDITSEA_SINCH_SMS_API_APP_ID"`
	CreditSeaSinchSmsApiUserName   string `envconfig:"CREDITSEA_SINCH_SMS_API_USERNAME"`
	CreditSeaSinchSmsApiPassword   string `envconfig:"CREDITSEA_SINCH_SMS_API_PASSWORD"`
	CreditSeaSinchSmsApiSender     string `envconfig:"CREDITSEA_SINCH_SMS_API_SENDER"`
	ConsumerDefaultClientWorkers   string `envconfig:"CONSUMER_DEFAULT_CLIENT_WORKERS" default:"5"`
	ConsumerClientWorkerOverrides  string `envconfig:"CONSUMER_CLIENT_WORKER_OVERRIDES"`
	ConsumerChannelWorkerOverrides string `envconfig:"CONSUMER_CHANNEL_WORKER_OVERRIDES" default:"wecredit:sms:60,wecredit:whatsapp:60,zapcash:rcs:20,zapcash:whatsapp:20,zapcash:push:20"`
	ConsumerClientBufferSize       string `envconfig:"CONSUMER_CLIENT_BUFFER_SIZE" default:"200"`
	GoMaxProcs                     string `envconfig:"GOMAXPROCS" default:"1"`
	LogLevel                       string `envconfig:"LOG_LEVEL" default:"info"`
	// ZapCashSendOpenHourIST is the ZapCash-only morning open (IST hour 0–23). Default 8 (8 AM).
	// Blank/non-numeric → 8. Explicit -1 disables the morning bound (cutoff-only).
	// Outside [open, cutoff) leftover SQS must not hit vendors (no overnight retries).
	ZapCashSendOpenHourIST string `envconfig:"ZAPCASH_SEND_OPEN_HOUR_IST" default:"8"`
	// ZapCashSendCutoffHourIST is the ZapCash-only hard send stop (IST hour 0–23). Default 21 (9 PM).
	// Blank/non-numeric → 21. Staging may set -1 to disable (never in prod).
	// WeCredit SMS + WhatsApp keep their own 20:00 IST policy (nurture COMM_DISPATCH_WINDOW_* +
	// sdk/policy/wecredit_sms.go for SMS); this knob must not gate WeCredit.
	ZapCashSendCutoffHourIST string `envconfig:"ZAPCASH_SEND_CUTOFF_HOUR_IST" default:"21"`
	// CommAsyncWriteChannels is the only async persistence control. Entries use
	// client:channel, for example wecredit:sms,wecredit:whatsapp. Blank is off.
	CommAsyncWriteChannels string `envconfig:"COMM_ASYNC_WRITE_CHANNELS"`
	// CommWriteStreamBudgetOverrides supplies the verified maximum stream-entry
	// budget per client/channel. Async enablement requires a positive budget.
	CommWriteStreamBudgetOverrides string `envconfig:"COMM_WRITE_STREAM_BUDGET_OVERRIDES"`
	// CommWriteWorkerOverrides controls internal SQL writers started by the one
	// globally leased lane owner. Entries use client:channel:workers.
	CommWriteWorkerOverrides string `envconfig:"COMM_WRITE_WORKER_OVERRIDES"`
	// CommSendPause pauses receive and/or vendor hits without always draining SQS.
	// Format: client:channel:poll|hold|skip or client:channel:VENDOR:poll|hold|skip
	// (comma-separated). AppConfig COMM_SEND_PAUSE overlays ENV at boot; change
	// requires redeploy/restart (no periodic reload). Prefer hold/poll over
	// ShouldHitVendor=0 when Meta/vendor is down and the backlog must be preserved.
	CommSendPause   string `envconfig:"COMM_SEND_PAUSE"`
	SMSWorkers      string `envconfig:"SMS_WORKERS"`
	WhatsAppWorkers string `envconfig:"WHATSAPP_WORKERS"`

	// Per-provider SMS, WhatsApp, and IVR outbound rate limits. Numbers are
	// client TOTALS shared across ECS tasks via Redis (see PROVIDER_RPS_TASK_SLOTS).
	// Overrides format: vendor:client:channel:rps | vendor:client:rps | vendor:rps.
	ProviderRPSDefault   string `envconfig:"PROVIDER_RPS_DEFAULT" default:"10"`
	ProviderRPSOverrides string `envconfig:"PROVIDER_RPS_OVERRIDES" default:"times:wecredit:sms:120,times:wecredit:whatsapp:120,sinch:wecredit:sms:120,sinch:wecredit:whatsapp:120,pinnacle:wecredit:sms:40,pinnacle:wecredit:whatsapp:40,vapio:wecredit:sms:100,pinnacle:zapcash:ivr:50"`
	// ProviderRPSTaskSlots must equal ECS autoscaling max. Redis-error fallback
	// uses floor(client_total / slots) per task.
	ProviderRPSTaskSlots string `envconfig:"PROVIDER_RPS_TASK_SLOTS" default:"2"`
	// ProviderRPSApprovedCaps ceilings for guardrail (same key shapes as overrides).
	// Client totals: Times/Sinch 120 SMS+WA, Pinnacle 40 SMS+WA, Vapio SMS 100,
	// Pinnacle Trustfin SMS 165 (~10k/min). The Trustfin override (85 ≈ 5.1k/min) is
	// AppConfig-only: a default override needs a matching task-def cap, or the
	// startup fallback fails validation.
	// AppConfig overrides this fallback so operational rate changes need no task-definition revision.
	ProviderRPSApprovedCaps string `envconfig:"PROVIDER_RPS_APPROVED_CAPS" default:"sinch:wecredit:whatsapp:120,times:wecredit:whatsapp:120,sinch:wecredit:sms:120,times:wecredit:sms:120,pinnacle:wecredit:whatsapp:40,pinnacle:wecredit:sms:40,vapio:wecredit:sms:100,pinnacle:zapcash:ivr:50,pinnacle:trustfin:sms:165"`

	// Sinch Email API Variables
	SinchEmailApiUrl   string `envconfig:"SINCH_EMAIL_API_URL"`
	SinchEmailApiToken string `envconfig:"SINCH_EMAIL_API_TOKEN"`

	// ZapCash Pinnacle Whatsapp Variables
	PinnacleZapcashWhatsappApiKey        string `envconfig:"PINNACLE_ZAPCASH_WHATSAPP_API_KEY"`
	PinnacleZapcashWhatsappMessageApiUrl string `envconfig:"PINNACLE_ZAPCASH_WHATSAPP_MESSAGE_API_URL"`
	PinnacleZapcashWabaId                string `envconfig:"PINNACLE_ZAPCASH_WABA_ID"`

	// ZapCash Pinnacle RCS Variables
	PinnacleZapcashRcsApiUrl             string `envconfig:"PINNACLE_ZAPCASH_RCS_API_URL"`
	PinnacleZapcashRcsApiKey             string `envconfig:"PINNACLE_ZAPCASH_RCS_API_KEY"`
	PinnacleZapcashRcsTransactionalBotId string `envconfig:"PINNACLE_ZAPCASH_RCS_TRANSACTIONAL_BOT_ID"`
	PinnacleZapcashRcsPromotionalBotId   string `envconfig:"PINNACLE_ZAPCASH_RCS_PROMOTIONAL_BOT_ID"`
	PinnacleZapcashRcsTtl                string `envconfig:"PINNACLE_ZAPCASH_RCS_TTL"`

	// ZapCash Pinnacle IVR. The URL is the REST prefix, not the portal /OBD/ path.
	PinnacleZapcashIvrApiUrl      string `envconfig:"PINNACLE_ZAPCASH_IVR_API_URL"`
	PinnacleZapcashIvrApiUsername string `envconfig:"PINNACLE_ZAPCASH_IVR_API_USERNAME"`
	PinnacleZapcashIvrApiPassword string `envconfig:"PINNACLE_ZAPCASH_IVR_API_PASSWORD"`

	// Pinnacle SMS API
	PinnacleSmsApiUrl      string `envconfig:"PINNACLE_SMS_API_URL"`
	PinnacleSmsAccessKey   string `envconfig:"PINNACLE_SMS_ACCESSKEY"`
	PinnacleSmsDltEntityId string `envconfig:"PINNACLE_SMS_DLT_ENTITY_ID"`

	// WeCredit Vapio SMS. The API key stays in the environment and is not logged.
	WeCreditVapioSmsApiUrl   string `envconfig:"WECREDIT_VAPIO_SMS_API_URL" default:"https://vapio.in/api.php"`
	WeCreditVapioSmsUsername string `envconfig:"WECREDIT_VAPIO_SMS_USERNAME"`
	WeCreditVapioSmsApiKey   string `envconfig:"WECREDIT_VAPIO_SMS_API_KEY"`
	WeCreditVapioSmsRoute    string `envconfig:"WECREDIT_VAPIO_SMS_ROUTE"`
}
