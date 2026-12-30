package pinnacleWhatsapp_test

import (
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/config"
	pinnacleWhatsapp "github.com/wecredit/communication-sdk/internal/channels/whatsapp/pinnacle"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	"github.com/wecredit/communication-sdk/sdk/models"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

func TestResolvePinnacleMessageURLPrefersBaseAppId(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs.PinnacleWhatsappBaseUrl = "https://partnersv1.pinbot.ai/v3"
	config.Configs.PinnacleWhatsappMessageApiUrl = "https://partnersv1.pinbot.ai/v3/OTHER/messages"
	config.Configs.PinnacleZapcashWhatsappMessageApiUrl = "https://zap.example/messages"

	got := pinnacleWhatsapp.ResolvePinnacleMessageURL("wecredit", "1000221073181482")
	want := "https://partnersv1.pinbot.ai/v3/1000221073181482/messages"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestResolvePinnacleMessageURLFallsBackToFullOverride(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs.PinnacleWhatsappBaseUrl = ""
	config.Configs.PinnacleWhatsappTemplateListBaseUrl = ""
	config.Configs.PinnacleWhatsappMessageApiUrl = "https://partnersv1.pinbot.ai/v3/FIXED/messages"

	got := pinnacleWhatsapp.ResolvePinnacleMessageURL("wecredit", "")
	want := "https://partnersv1.pinbot.ai/v3/FIXED/messages"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestResolvePinnacleMessageURLZapCash(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs.PinnacleZapcashWhatsappMessageApiUrl = "https://zap.example/v3/Z/messages"
	config.Configs.PinnacleWhatsappBaseUrl = "https://partnersv1.pinbot.ai/v3"

	got := pinnacleWhatsapp.ResolvePinnacleMessageURL(variables.ZapCash, "ignored")
	want := "https://zap.example/v3/Z/messages"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestPinnacleWhatsAppDoesNotBorrowAnotherClientConfiguration(t *testing.T) {
	previous := config.Configs
	t.Cleanup(func() { config.Configs = previous })
	config.Configs = models.Config{
		PinnacleWhatsappBaseUrl:              "https://wecredit.example",
		PinnacleZapcashWhatsappApiKey:        "zapcash-key",
		PinnacleZapcashWhatsappMessageApiUrl: "https://zapcash.example/messages",
	}
	if got := pinnacleWhatsapp.ResolvePinnacleMessageURL("trustfin", "app"); got != "" {
		t.Fatalf("TrustFin received a non-owned URL: %s", got)
	}
	response := pinnacleWhatsapp.HitPinnacleWhatsappApi(extapimodels.WhatsappRequestBody{
		Client: "wecredit", AppId: "app", WabaNumber: "waba",
	})
	if response.IsSent || !strings.Contains(response.ResponseMessage, "API key is missing") {
		t.Fatalf("expected missing WeCredit key before provider call, got %+v", response)
	}
	config.Configs.PinnacleWhatsappBaseUrl = ""
	if got := pinnacleWhatsapp.ResolvePinnacleMessageURL("wecredit", "app"); got != "" {
		t.Fatalf("WeCredit received ZapCash URL: %s", got)
	}
}
