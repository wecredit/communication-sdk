package csvfallback

import (
	"errors"
	"fmt"
	"strings"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// Lane IDs for CSV Marketing-bypass publish + consume.
const (
	LaneWeCreditWhatsapp = "wecredit-whatsapp"
	LaneWeCreditSMS      = "wecredit-sms"
	LaneTrustfinWhatsapp = "trustfin-whatsapp"
	LaneTrustfinSMS      = "trustfin-sms"
	LaneZapCashWhatsapp  = "zapcash-whatsapp"
	LaneZapCashRCS       = "zapcash-rcs"
	LaneZapCashPush      = "zapcash-push"
	LaneZapCashIVR       = "zapcash-ivr"
)

// Schema kinds control required CSV columns and payload builders.
const (
	SchemaMarketingWA  = "marketing_wa"
	SchemaMarketingSMS = "marketing_sms"
	// SchemaZapCash is the collection-shaped CSV shared by every ZapCash lane.
	SchemaZapCash = "zapcash_collection"
)

// Async persistence uses client=csvfallback and channel=<LaneID>.
const AsyncClient = "csvfallback"

const defaultZapCashAuditTable = "CsvZapcashFallbackAudit"

// Lane describes one CSV fallback client/channel contract.
type Lane struct {
	ID           string
	Client       string // business Client on the SQS payload
	Channel      string // WHATSAPP / SMS / RCS / PUSH / IVR
	Schema       string
	CutoffHour   int // IST publish hard-stop (hour >= cutoff pauses)
	AsyncChannel string
}

var lanes = map[string]Lane{
	LaneWeCreditWhatsapp: {
		ID: LaneWeCreditWhatsapp, Client: variables.WeCredit, Channel: variables.WhatsApp,
		Schema: SchemaMarketingWA, CutoffHour: 20, AsyncChannel: LaneWeCreditWhatsapp,
	},
	LaneWeCreditSMS: {
		ID: LaneWeCreditSMS, Client: variables.WeCredit, Channel: variables.SMS,
		Schema: SchemaMarketingSMS, CutoffHour: 20, AsyncChannel: LaneWeCreditSMS,
	},
	LaneTrustfinWhatsapp: {
		ID: LaneTrustfinWhatsapp, Client: variables.TrustFin, Channel: variables.WhatsApp,
		Schema: SchemaMarketingWA, CutoffHour: 20, AsyncChannel: LaneTrustfinWhatsapp,
	},
	LaneTrustfinSMS: {
		ID: LaneTrustfinSMS, Client: variables.TrustFin, Channel: variables.SMS,
		Schema: SchemaMarketingSMS, CutoffHour: 20, AsyncChannel: LaneTrustfinSMS,
	},
	LaneZapCashWhatsapp: {
		ID: LaneZapCashWhatsapp, Client: variables.ZapCash, Channel: variables.WhatsApp,
		Schema: SchemaZapCash, CutoffHour: 21, AsyncChannel: LaneZapCashWhatsapp,
	},
	LaneZapCashRCS: {
		ID: LaneZapCashRCS, Client: variables.ZapCash, Channel: variables.RCS,
		Schema: SchemaZapCash, CutoffHour: 21, AsyncChannel: LaneZapCashRCS,
	},
	LaneZapCashPush: {
		ID: LaneZapCashPush, Client: variables.ZapCash, Channel: variables.PUSH,
		Schema: SchemaZapCash, CutoffHour: 21, AsyncChannel: LaneZapCashPush,
	},
	LaneZapCashIVR: {
		ID: LaneZapCashIVR, Client: variables.ZapCash, Channel: variables.IVR,
		Schema: SchemaZapCash, CutoffHour: 21, AsyncChannel: LaneZapCashIVR,
	},
}

var laneOrder = []string{
	LaneWeCreditWhatsapp, LaneWeCreditSMS, LaneTrustfinWhatsapp, LaneTrustfinSMS,
	LaneZapCashWhatsapp, LaneZapCashRCS, LaneZapCashPush, LaneZapCashIVR,
}

// ResolveLane returns a registered lane or an error.
func ResolveLane(id string) (Lane, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" {
		id = LaneWeCreditWhatsapp
	}
	lane, ok := lanes[id]
	if !ok {
		return Lane{}, fmt.Errorf("unsupported csv fallback lane %q", id)
	}
	return lane, nil
}

// ResolveStartLane picks the lane for start/resume. A blank request lane reuses
// the stored job lane so a non-WhatsApp resume does not fall back to WeCredit WA.
func ResolveStartLane(requestLane, storedLane string) (Lane, error) {
	requestLane = strings.TrimSpace(requestLane)
	storedLane = strings.TrimSpace(storedLane)
	if requestLane == "" {
		requestLane = storedLane
	}
	lane, err := ResolveLane(requestLane)
	if err != nil {
		return Lane{}, err
	}
	if storedLane != "" && !strings.EqualFold(storedLane, lane.ID) {
		return Lane{}, fmt.Errorf("%w: job lane is %s, request lane is %s", ErrJobLaneMismatch, storedLane, lane.ID)
	}
	return lane, nil
}

// ErrJobLaneMismatch means a job name belongs to a different lane than the request URL.
var ErrJobLaneMismatch = errors.New("csv fallback job belongs to another lane")

// StoredJobLane is the lane that owns a recorded job. A recorded job without a
// lane predates lane binding and belongs to wecredit-whatsapp. A job hash that
// holds only a pause flag is not recorded and returns blank.
func StoredJobLane(state JobState) string {
	if lane := strings.ToLower(strings.TrimSpace(state.Lane)); lane != "" {
		return lane
	}
	if strings.TrimSpace(state.Status) == "" && strings.TrimSpace(state.RunID) == "" &&
		strings.TrimSpace(state.FilePath) == "" && strings.TrimSpace(state.S3Key) == "" {
		return ""
	}
	return LaneWeCreditWhatsapp
}

// EnsureJobLane rejects reading or pausing a recorded job through another lane.
func EnsureJobLane(state JobState, laneID string) error {
	stored := StoredJobLane(state)
	if stored == "" || strings.EqualFold(stored, strings.TrimSpace(laneID)) {
		return nil
	}
	return fmt.Errorf("%w: job lane is %s, request lane is %s", ErrJobLaneMismatch, stored, strings.TrimSpace(laneID))
}

// MustLane is ResolveLane that panics (tests / internal defaults only).
func MustLane(id string) Lane {
	lane, err := ResolveLane(id)
	if err != nil {
		panic(err)
	}
	return lane
}

// AllLanes returns a stable copy of registered lanes.
func AllLanes() []Lane {
	out := make([]Lane, 0, len(laneOrder))
	for _, id := range laneOrder {
		out = append(out, lanes[id])
	}
	return out
}

// QueueURL returns the dedicated SQS URL for the lane (may be blank).
func (l Lane) QueueURL() string {
	switch l.ID {
	case LaneWeCreditWhatsapp:
		return strings.TrimSpace(config.Configs.AwsWeCreditCsvWhatsappQueueUrl)
	case LaneWeCreditSMS:
		return strings.TrimSpace(config.Configs.AwsWeCreditCsvSmsQueueUrl)
	case LaneTrustfinWhatsapp:
		return strings.TrimSpace(config.Configs.AwsTrustfinCsvWhatsappQueueUrl)
	case LaneTrustfinSMS:
		return strings.TrimSpace(config.Configs.AwsTrustfinCsvSmsQueueUrl)
	case LaneZapCashWhatsapp:
		return strings.TrimSpace(config.Configs.AwsZapCashCsvWhatsappQueueUrl)
	case LaneZapCashRCS:
		return strings.TrimSpace(config.Configs.AwsZapCashCsvRcsQueueUrl)
	case LaneZapCashPush:
		return strings.TrimSpace(config.Configs.AwsZapCashCsvPushQueueUrl)
	case LaneZapCashIVR:
		return strings.TrimSpace(config.Configs.AwsZapCashCsvIvrQueueUrl)
	default:
		return ""
	}
}

// QueueURLEnvName is the ENV key operators must set for live publish/consume.
func (l Lane) QueueURLEnvName() string {
	switch l.ID {
	case LaneWeCreditWhatsapp:
		return "AWS_WECREDIT_CSV_WHATSAPP_QUEUE_URL"
	case LaneWeCreditSMS:
		return "AWS_WECREDIT_CSV_SMS_QUEUE_URL"
	case LaneTrustfinWhatsapp:
		return "AWS_TRUSTFIN_CSV_WHATSAPP_QUEUE_URL"
	case LaneTrustfinSMS:
		return "AWS_TRUSTFIN_CSV_SMS_QUEUE_URL"
	case LaneZapCashWhatsapp:
		return "AWS_ZAPCASH_CSV_WHATSAPP_QUEUE_URL"
	case LaneZapCashRCS:
		return "AWS_ZAPCASH_CSV_RCS_QUEUE_URL"
	case LaneZapCashPush:
		return "AWS_ZAPCASH_CSV_PUSH_QUEUE_URL"
	case LaneZapCashIVR:
		return "AWS_ZAPCASH_CSV_IVR_QUEUE_URL"
	default:
		return ""
	}
}

func isLaneID(name string) bool {
	_, ok := lanes[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// AuditTable returns the Tech MySQL audit table for the lane.
// ZapCash lanes share one table keyed by EventId with a Channel column.
func (l Lane) AuditTable() string {
	switch l.ID {
	case LaneWeCreditWhatsapp:
		name := strings.TrimSpace(config.Configs.CsvWhatsappFallbackAuditTable)
		if name == "" {
			return "CsvWhatsappFallbackAudit"
		}
		return name
	case LaneWeCreditSMS:
		name := strings.TrimSpace(config.Configs.CsvSmsFallbackAuditTable)
		if name == "" {
			return "CsvSmsFallbackAudit"
		}
		return name
	case LaneTrustfinWhatsapp:
		name := strings.TrimSpace(config.Configs.CsvTrustfinWhatsappFallbackAuditTable)
		if name == "" {
			return "CsvTrustfinWhatsappFallbackAudit"
		}
		return name
	case LaneTrustfinSMS:
		name := strings.TrimSpace(config.Configs.CsvTrustfinSmsFallbackAuditTable)
		if name == "" {
			return "CsvTrustfinSmsFallbackAudit"
		}
		return name
	case LaneZapCashWhatsapp, LaneZapCashRCS, LaneZapCashPush, LaneZapCashIVR:
		name := strings.TrimSpace(config.Configs.CsvZapCashFallbackAuditTable)
		if name == "" {
			return defaultZapCashAuditTable
		}
		return name
	default:
		return ""
	}
}

// IsAuditTable is true when name is the configured audit table of some lane.
func IsAuditTable(name string) bool {
	name = strings.TrimSpace(name)
	for _, lane := range AllLanes() {
		if name != "" && strings.EqualFold(name, lane.AuditTable()) {
			return true
		}
	}
	return false
}

// IsWhatsApp is true for WA lanes.
func (l Lane) IsWhatsApp() bool {
	return strings.EqualFold(l.Channel, variables.WhatsApp)
}

// IsSMS is true for SMS lanes.
func (l Lane) IsSMS() bool {
	return strings.EqualFold(l.Channel, variables.SMS)
}

// IsZapCash is true for the collection-shaped ZapCash lanes.
func (l Lane) IsZapCash() bool {
	return l.Schema == SchemaZapCash
}

// LaneFromQueueURL maps a consumer queue URL onto a CSV lane (empty if not a CSV queue).
func LaneFromQueueURL(queueURL string) (Lane, bool) {
	u := strings.TrimSpace(queueURL)
	if u == "" {
		return Lane{}, false
	}
	for _, lane := range AllLanes() {
		if q := lane.QueueURL(); q != "" && q == u {
			return lane, true
		}
	}
	return Lane{}, false
}

// LaneFromPayload picks the CSV lane from business Client + Channel (Source=csvfallback).
func LaneFromPayload(client, channel string) (Lane, bool) {
	c := strings.ToLower(strings.TrimSpace(client))
	ch := strings.ToUpper(strings.TrimSpace(channel))
	for _, lane := range AllLanes() {
		if strings.EqualFold(lane.Client, c) && strings.EqualFold(lane.Channel, ch) {
			return lane, true
		}
	}
	return Lane{}, false
}
