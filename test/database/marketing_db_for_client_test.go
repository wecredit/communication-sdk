package database_test

import (
	"testing"

	"github.com/wecredit/communication-sdk/internal/database"
	"gorm.io/gorm"
)

func TestMarketingDBForClient(t *testing.T) {
	prevMarketing := database.DBMarketing
	prevTrustfin := database.DBTrustfinMarketing
	t.Cleanup(func() {
		database.DBMarketing = prevMarketing
		database.DBTrustfinMarketing = prevTrustfin
	})

	marketing := &gorm.DB{}
	trustfin := &gorm.DB{}
	database.DBMarketing = marketing
	database.DBTrustfinMarketing = trustfin

	if got := database.MarketingDBForClient("wecredit"); got != marketing {
		t.Fatalf("wecredit pool = %p, want %p", got, marketing)
	}
	if got := database.MarketingDBForClient("trustfin"); got != trustfin {
		t.Fatalf("trustfin pool = %p, want %p", got, trustfin)
	}
	if got := database.MarketingDBForClient(" TrustFin "); got != trustfin {
		t.Fatalf("trimmed trustfin pool = %p, want %p", got, trustfin)
	}
}