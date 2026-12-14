package channelHelper_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/internal/channels/channelHelper"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

func TestParseCommSendPauseOverlayModes(t *testing.T) {
	if err := channelHelper.ValidateCommSendPauseOverlay("wecredit:whatsapp:hold,zapcash:whatsapp:TIMES:skip,trustfin:whatsapp:poll"); err != nil {
		t.Fatalf("ValidateCommSendPauseOverlay: %v", err)
	}
}

func TestParseCommSendPauseOverlayRejectsBadMode(t *testing.T) {
	if err := channelHelper.ValidateCommSendPauseOverlay("wecredit:whatsapp:drain"); err == nil {
		t.Fatal("expected error for bad mode")
	}
}

func TestCommSendPauseOverlayHoldAndPoll(t *testing.T) {
	channelHelper.SetCommSendPauseOverlay("wecredit:whatsapp:hold,zapcash:whatsapp:poll")
	t.Cleanup(func() { channelHelper.SetCommSendPauseOverlay("") })

	hold := channelHelper.EvaluateCommSendPause("wecredit", "WHATSAPP", "TIMES")
	if !hold.HoldQueue() || hold.PausePoll {
		t.Fatalf("wecredit hold decision=%+v", hold)
	}

	poll := channelHelper.EvaluateCommSendPauseLane("zapcash", "whatsapp")
	if !poll.PausePoll || poll.HoldQueue() {
		t.Fatalf("zapcash poll decision=%+v", poll)
	}
}

func TestCommSendPauseOverlayVendorScopedHold(t *testing.T) {
	channelHelper.SetCommSendPauseOverlay("wecredit:whatsapp:TIMES:hold")
	t.Cleanup(func() { channelHelper.SetCommSendPauseOverlay("") })

	beforeVendor := channelHelper.EvaluateCommSendPause("wecredit", "WHATSAPP", "")
	if beforeVendor.HoldQueue() {
		t.Fatalf("blank vendor must not apply vendor-scoped hold: %+v", beforeVendor)
	}

	times := channelHelper.EvaluateCommSendPause("wecredit", "WHATSAPP", "TIMES")
	if !times.HoldQueue() {
		t.Fatalf("TIMES should hold: %+v", times)
	}

	sinch := channelHelper.EvaluateCommSendPause("wecredit", "WHATSAPP", "SINCH")
	if sinch.HoldQueue() || sinch.PauseHit {
		t.Fatalf("SINCH must not hold: %+v", sinch)
	}
}

func TestCommSendPauseOverlaySkipDrainsNotHold(t *testing.T) {
	channelHelper.SetCommSendPauseOverlay("wecredit:whatsapp:skip")
	t.Cleanup(func() { channelHelper.SetCommSendPauseOverlay("") })

	d := channelHelper.EvaluateCommSendPause("wecredit", "WHATSAPP", "SINCH")
	if !d.SkipAndDrain() || d.HoldQueue() {
		t.Fatalf("skip should drain not hold: %+v", d)
	}
}

func TestCommSendPauseClientsTableFlags(t *testing.T) {
	cache.InitializeCache()
	ok := cache.GetCache().Set(cache.ClientsData, map[string]map[string]interface{}{
		"Name:wecredit|Channel:WHATSAPP": {
			"PausePoll":  int64(0),
			"PauseHit":   int64(variables.Active),
			"PauseDrain": int64(variables.Active),
		},
	})
	if !ok {
		t.Fatal("failed to seed ClientsData")
	}
	cache.GetCache().Wait()
	channelHelper.SetCommSendPauseOverlay("")
	t.Cleanup(func() { channelHelper.SetCommSendPauseOverlay("") })

	d := channelHelper.EvaluateCommSendPause("wecredit", "WHATSAPP", "TIMES")
	if !d.HoldQueue() {
		t.Fatalf("clients flags should hold: %+v", d)
	}
}

func TestCommSendPauseVendorFlagsORMergeClientAndGeneric(t *testing.T) {
	cache.InitializeCache()
	ok := cache.GetCache().Set(cache.VendorsData, map[string]map[string]interface{}{
		"Name:TIMES|Channel:WHATSAPP|Client:wecredit": {
			"PauseHit":   int64(variables.Active),
			"PauseDrain": int64(0),
		},
		"Name:TIMES|Channel:WHATSAPP|Client:": {
			"PauseHit":   int64(0),
			"PauseDrain": int64(variables.Active),
		},
	})
	if !ok {
		t.Fatal("failed to seed VendorsData")
	}
	cache.GetCache().Wait()
	channelHelper.SetCommSendPauseOverlay("")
	t.Cleanup(func() { channelHelper.SetCommSendPauseOverlay("") })

	d := channelHelper.EvaluateCommSendPause("wecredit", "WHATSAPP", "TIMES")
	if !d.HoldQueue() {
		t.Fatalf("client PauseHit + generic PauseDrain should OR-merge to hold: %+v", d)
	}
}

func TestShouldHitVendorForSendSkip(t *testing.T) {
	cache.InitializeCache()
	ok := cache.GetCache().Set(cache.ClientsData, map[string]map[string]interface{}{
		"Name:wecredit|Channel:SMS": {
			"ShouldHitVendor": int64(variables.Active),
		},
	})
	if !ok {
		t.Fatal("failed to seed ClientsData")
	}
	cache.GetCache().Wait()
	channelHelper.SetCommSendPauseOverlay("wecredit:sms:skip")
	t.Cleanup(func() { channelHelper.SetCommSendPauseOverlay("") })

	if channelHelper.ShouldHitVendorForSend("wecredit", "SMS", "TIMES") {
		t.Fatal("skip must make ShouldHitVendorForSend false")
	}
	if !channelHelper.ShouldHitVendor("wecredit", "SMS") {
		t.Fatal("ShouldHitVendor itself stays on during skip")
	}
}
