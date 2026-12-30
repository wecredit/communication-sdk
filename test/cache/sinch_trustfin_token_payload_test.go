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
		SinchWhatsappGrantType:         "password",
		SinchWhatsappClientId:          "wecredit-client",
		SinchWhatsappUserName:          "wecredit-user",
		SinchWhatsappPassword:          "wecredit-pass",
		TrustfinSinchWhatsappGrantType: "password",
		TrustfinSinchWhatsappClientId:  "trustfin-client",
		TrustfinSinchWhatsappUsername:  "trustfin-user",
		TrustfinSinchWhatsappPassword:  "trustfin-pass",
	}

	trustfin := cache.SinchWhatsappTokenPayloadForTest("trustfin")
	if trustfin["username"] != "trustfin-user" || trustfin["password"] != "trustfin-pass" {
		t.Fatalf("trustfin payload = %#v", trustfin)
	}
	if trustfin["client_id"] != "trustfin-client" {
		t.Fatalf("trustfin client_id = %q, want trustfin-client", trustfin["client_id"])
	}
	if trustfin["grant_type"] != "password" {
		t.Fatalf("trustfin grant_type = %q, want password", trustfin["grant_type"])
	}
	if trustfin["username"] == config.Configs.SinchWhatsappUserName {
		t.Fatal("trustfin must not use WeCredit Sinch username")
	}
	if trustfin["client_id"] == config.Configs.SinchWhatsappClientId {
		t.Fatal("trustfin must not use WeCredit Sinch client_id")
	}
	if got := cache.SinchWhatsappOAuthClientIDForTest("trustfin"); got != "trustfin-client" {
		t.Fatalf("refresh client_id = %q, want trustfin-client", got)
	}
	if got := cache.SinchWhatsappOAuthClientIDForTest("wecredit"); got != "wecredit-client" {
		t.Fatalf("wecredit refresh client_id = %q, want wecredit-client", got)
	}

	config.Configs.TrustfinSinchWhatsappUsername = ""
	config.Configs.TrustfinSinchWhatsappPassword = ""
	config.Configs.TrustfinSinchWhatsappClientId = ""
	config.Configs.TrustfinSinchWhatsappGrantType = ""
	empty := cache.SinchWhatsappTokenPayloadForTest("trustfin")
	if empty["username"] != "" || empty["password"] != "" || empty["client_id"] != "" || empty["grant_type"] != "" {
		t.Fatalf("empty trustfin creds must stay empty, got %#v", empty)
	}
	if got := cache.SinchWhatsappOAuthClientIDForTest("TrustFin"); got != "" {
		t.Fatalf("empty trustfin refresh client_id must stay empty, got %q", got)
	}
}

func TestSinchWhatsAppTrustfinCredentialsAllowEqualValuesButRequireOwnConfiguration(t *testing.T) {
	previous := config.Configs
	t.Cleanup(func() { config.Configs = previous })
	config.Configs = models.Config{
		SinchWhatsappGrantType: "password", SinchWhatsappClientId: "shared-client",
		SinchWhatsappUserName: "shared-user", SinchWhatsappPassword: "shared-pass",
		TrustfinSinchWhatsappGrantType: "password", TrustfinSinchWhatsappClientId: "shared-client",
		TrustfinSinchWhatsappUsername: "shared-user", TrustfinSinchWhatsappPassword: "shared-pass",
	}
	if err := cache.ValidateSinchWhatsappCredentials("trustfin"); err != nil {
		t.Fatalf("equal configured credentials are allowed: %v", err)
	}
	config.Configs.TrustfinSinchWhatsappPassword = " "
	if err := cache.ValidateSinchWhatsappCredentials("trustfin"); err == nil {
		t.Fatal("TrustFin must reject a missing password even when WeCredit's password is configured")
	}
	if err := cache.ValidateSinchWhatsappCredentials("api-engine-trustfin"); err == nil {
		t.Fatal("an unrelated inventory key must not receive WeCredit credentials")
	}
}
