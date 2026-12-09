package database_test

import (
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/sdk/models"
)

func TestTrustfinMarketingConnParamsRequiresDedicatedCreds(t *testing.T) {
	_, _, _, _, _, err := database.TrustfinMarketingConnParams(models.Config{})
	if err != nil {
		t.Fatalf("blank name should skip: %v", err)
	}

	_, _, _, _, _, err = database.TrustfinMarketingConnParams(models.Config{
		DbNameTrustfinMarketing: "TrustFin_Marketing",
		DbServerMarketing:       "wc-host",
		DbUserMarketing:         "wc-user",
		DbPasswordMarketing:     "wc-pass",
		DbServerAnalytical:      "an-host",
		DbUserAnalytical:        "an-user",
		DbPasswordAnalytical:    "an-pass",
	})
	if err == nil || !strings.Contains(err.Error(), "no WeCredit Marketing credential fallback") {
		t.Fatalf("expected fail-closed without Trustfin creds, got %v", err)
	}

	server, port, user, password, name, err := database.TrustfinMarketingConnParams(models.Config{
		DbNameTrustfinMarketing:     "TrustFin_Marketing",
		DbServerTrustfinMarketing:   "tf-host",
		DbUserTrustfinMarketing:     "tf-user",
		DbPasswordTrustfinMarketing: "tf-pass",
	})
	if err != nil {
		t.Fatalf("dedicated creds: %v", err)
	}
	if server != "tf-host" || user != "tf-user" || password != "tf-pass" || name != "TrustFin_Marketing" {
		t.Fatalf("got %q %q %q %q", server, user, password, name)
	}
	if port != "1433" {
		t.Fatalf("default port = %q, want 1433", port)
	}
}
