package channelHelper

import (
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// COMM_SEND_PAUSE (ENV/AppConfig at boot) gates SQS receive and vendor hits
// without always draining queues. Redeploy/restart to change.
//
// Clients.ShouldHitVendor=0 remains the skip-and-ACK kill switch.
// These toggles add:
//   - PausePoll  — stop ReceiveMessage for a client+channel lane
//   - PauseHit   — skip vendor APIs
//   - PauseDrain — with PauseHit, hold the SQS message (no delete)
//
// Sources (OR-merged; applied once at process start):
//  1. AppConfig / ENV COMM_SEND_PAUSE overlay
//  2. Clients.PausePoll / PauseHit / PauseDrain
//  3. Vendors.PauseHit / PauseDrain
//
// Format: client:channel:poll|hold|skip or client:channel:VENDOR:poll|hold|skip

const (
	commSendPauseModePoll = "poll"
	commSendPauseModeHold = "hold"
	commSendPauseModeSkip = "skip"

	// CommSendPauseHoldDeferSeconds parks a held message so workers do not tight-loop Receive.
	CommSendPauseHoldDeferSeconds int64 = 60
)

// CommSendPauseDecision is the merged pause outcome for one message / lane.
type CommSendPauseDecision struct {
	PausePoll  bool
	PauseHit   bool
	PauseDrain bool
	Reason     string
}

// HoldQueue is true when the message must not hit a vendor and must not be ACKed.
func (d CommSendPauseDecision) HoldQueue() bool {
	return d.PauseHit && d.PauseDrain
}

// SkipAndDrain is true when the message must not hit a vendor but may be deleted
// (same operational outcome as ShouldHitVendor off).
func (d CommSendPauseDecision) SkipAndDrain() bool {
	return d.PauseHit && !d.PauseDrain
}

type commSendPauseRule struct {
	client  string
	channel string
	vendor  string
	mode    string
}

type commSendPauseSnapshot struct {
	overlay []commSendPauseRule
}

var commSendPauseLive atomic.Value // stores commSendPauseSnapshot

func init() {
	commSendPauseLive.Store(commSendPauseSnapshot{})
}

// ApplyCommSendPause installs COMM_SEND_PAUSE once at process start.
func ApplyCommSendPause(raw string) {
	SetCommSendPauseOverlay(raw)
}

// SetCommSendPauseOverlay replaces the AppConfig/ENV overlay (tests / boot).
func SetCommSendPauseOverlay(raw string) {
	rules, err := parseCommSendPauseOverlay(raw)
	if err != nil {
		utils.Error(fmt.Errorf("COMM_SEND_PAUSE invalid; keeping previous overlay: %w", err))
		return
	}
	commSendPauseLive.Store(commSendPauseSnapshot{overlay: rules})
	if len(rules) == 0 {
		utils.Info("COMM_SEND_PAUSE overlay cleared")
		return
	}
	utils.Info(fmt.Sprintf("COMM_SEND_PAUSE overlay loaded rules=%d", len(rules)))
}

func parseCommSendPauseOverlay(raw string) ([]commSendPauseRule, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []commSendPauseRule
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, ":")
		if len(parts) != 3 && len(parts) != 4 {
			return nil, fmt.Errorf("invalid COMM_SEND_PAUSE entry %q (want client:channel:mode or client:channel:vendor:mode)", entry)
		}
		client := strings.ToLower(strings.TrimSpace(parts[0]))
		channel := strings.ToUpper(strings.TrimSpace(parts[1]))
		mode := strings.ToLower(strings.TrimSpace(parts[len(parts)-1]))
		if client == "" || channel == "" {
			return nil, fmt.Errorf("invalid COMM_SEND_PAUSE entry %q: blank client/channel", entry)
		}
		switch mode {
		case commSendPauseModePoll, commSendPauseModeHold, commSendPauseModeSkip:
		default:
			return nil, fmt.Errorf("invalid COMM_SEND_PAUSE mode %q in %q (want poll|hold|skip)", mode, entry)
		}
		rule := commSendPauseRule{client: client, channel: channel, mode: mode}
		if len(parts) == 4 {
			rule.vendor = strings.ToUpper(strings.TrimSpace(parts[2]))
			if rule.vendor == "" {
				return nil, fmt.Errorf("invalid COMM_SEND_PAUSE entry %q: blank vendor", entry)
			}
		}
		out = append(out, rule)
	}
	return out, nil
}

// ValidateCommSendPauseOverlay returns an error when COMM_SEND_PAUSE cannot be parsed.
func ValidateCommSendPauseOverlay(raw string) error {
	_, err := parseCommSendPauseOverlay(raw)
	return err
}

// EvaluateCommSendPauseLane is used by the SQS poller (no vendor yet).
func EvaluateCommSendPauseLane(client, channel string) CommSendPauseDecision {
	return EvaluateCommSendPause(client, channel, "")
}

// EvaluateCommSendPause merges overlay + Clients + Vendors for one send.
func EvaluateCommSendPause(client, channel, vendor string) CommSendPauseDecision {
	client = strings.ToLower(strings.TrimSpace(client))
	channel = strings.ToUpper(strings.TrimSpace(channel))
	vendor = strings.ToUpper(strings.TrimSpace(vendor))

	var d CommSendPauseDecision
	snap, _ := commSendPauseLive.Load().(commSendPauseSnapshot)

	for _, rule := range snap.overlay {
		if rule.client != client || rule.channel != channel {
			continue
		}
		if rule.vendor != "" && rule.vendor != vendor {
			if vendor == "" && rule.mode != commSendPauseModePoll {
				continue
			}
			if vendor != "" && rule.vendor != vendor {
				continue
			}
		}
		applyCommSendPauseMode(&d, rule.mode, "overlay:"+rule.mode)
	}

	applyCommSendPauseClientFlags(&d, client, channel)
	if vendor != "" {
		applyCommSendPauseVendorFlags(&d, client, channel, vendor)
	}
	return d
}

func applyCommSendPauseMode(d *CommSendPauseDecision, mode, reason string) {
	switch mode {
	case commSendPauseModePoll:
		d.PausePoll = true
	case commSendPauseModeHold:
		d.PauseHit = true
		d.PauseDrain = true
	case commSendPauseModeSkip:
		d.PauseHit = true
	}
	if d.Reason == "" {
		d.Reason = reason
	} else {
		d.Reason = d.Reason + "," + reason
	}
}

func applyCommSendPauseClientFlags(d *CommSendPauseDecision, client, channel string) {
	if cache.GetCache() == nil {
		return
	}
	clientDetails, found := cache.GetCache().GetMappedData(cache.ClientsData)
	if !found {
		return
	}
	key := clientChannelCacheKey(client, channel)
	row, ok := clientDetails[key]
	if !ok {
		return
	}
	if commSendPauseFlagActive(row["PausePoll"]) {
		d.PausePoll = true
		appendCommSendPauseReason(d, "clients:PausePoll")
	}
	if commSendPauseFlagActive(row["PauseHit"]) {
		d.PauseHit = true
		appendCommSendPauseReason(d, "clients:PauseHit")
	}
	if commSendPauseFlagActive(row["PauseDrain"]) {
		d.PauseDrain = true
		appendCommSendPauseReason(d, "clients:PauseDrain")
	}
}

func applyCommSendPauseVendorFlags(d *CommSendPauseDecision, client, channel, vendor string) {
	if cache.GetCache() == nil {
		return
	}
	vendors, found := cache.GetCache().GetMappedData(cache.VendorsData)
	if !found {
		return
	}
	baseKey := fmt.Sprintf("Name:%s|Channel:%s", vendor, channel)
	keys := []string{
		fmt.Sprintf("%s|Client:%s", baseKey, client),
		fmt.Sprintf("%s|Client:", baseKey),
	}
	for _, key := range keys {
		row, ok := vendors[key]
		if !ok {
			continue
		}
		if commSendPauseFlagActive(row["PauseHit"]) {
			d.PauseHit = true
			appendCommSendPauseReason(d, "vendors:PauseHit")
		}
		if commSendPauseFlagActive(row["PauseDrain"]) {
			d.PauseDrain = true
			appendCommSendPauseReason(d, "vendors:PauseDrain")
		}
		// OR-merge client-specific and generic Client:"" rows (do not return early).
	}
}

func appendCommSendPauseReason(d *CommSendPauseDecision, part string) {
	if d.Reason == "" {
		d.Reason = part
		return
	}
	d.Reason = d.Reason + "," + part
}

func commSendPauseFlagActive(v interface{}) bool {
	switch x := v.(type) {
	case int64:
		return x == variables.Active
	case int:
		return int64(x) == variables.Active
	case bool:
		return x
	case string:
		s := strings.TrimSpace(strings.ToLower(x))
		return s == "1" || s == "true" || s == "yes"
	default:
		return false
	}
}
