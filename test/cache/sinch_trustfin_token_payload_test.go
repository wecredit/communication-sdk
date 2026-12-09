package cache_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/models"
)

func TestSinchWhatsappTokenPayloadTrustfinIsolation(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })

	config.Configs = models.Config{
		SinchWhatsappGrantType:        "password",
		SinchWhatsappClientId:         "shared-client",
		SinchWhatsappUserName:         "wecredit-user",
		SinchWhatsappPassword:         "wecredit-pass",
		TrustfinSinchWhatsappUsername: "trustfin-user",
		TrustfinSinchWhatsappPassword: "trustfin-pass",
	}

	trustfin := cache.SinchWhatsappTokenPayloadForTest("trustfin")
	if trustfin["username"] != "trustfin-user" || trustfin["password"] != "trustfin-pass" {
		t.Fatalf("trustfin payload = %#v", trustfin)
	}
	if trustfin["username"] == config.Configs.SinchWhatsappUserName {
		t.Fatal("trustfin must not use WeCredit Sinch username")
	}

	config.Configs.TrustfinSinchWhatsappUsername = ""
	config.Configs.TrustfinSinchWhatsappPassword = ""
	empty := cache.SinchWhatsappTokenPayloadForTest("trustfin")
	if empty["username"] != "" || empty["password"] != "" {
		t.Fatalf("empty trustfin creds must stay empty, got %#v", empty)
	}
}