package whatsapp_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/config"
	times "github.com/wecredit/communication-sdk/internal/channels/whatsapp/times"
	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	"github.com/wecredit/communication-sdk/sdk/models"
)

func TestTimesWhatsAppRejectsMissingTemplateAppID(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Times must reject a missing template AppId before making a provider request")
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(provider.Close)
	previous := config.Configs
	t.Cleanup(func() { config.Configs = previous })

	for _, mode := range []string{"sync", "async"} {
		t.Run(mode, func(t *testing.T) {
			config.Configs = models.Config{
				TimesWpApiMode: mode, TimesWpAPIToken: "shared-token",
				TimesWpApiUrl: provider.URL, TimesWpAsyncApiUrl: provider.URL,
			}
			result := times.HitTimesWhatsappApi(extapimodels.WhatsappRequestBody{Client: "wecredit", AppId: " "})
			if result.IsSent || !strings.Contains(result.ResponseMessage, "AppId is missing") {
				t.Fatalf("expected missing AppId failure, got %+v", result)
			}
		})
	}
}
