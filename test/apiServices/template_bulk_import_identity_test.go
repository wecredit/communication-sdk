package apiServices_test

import (
	"errors"
	"testing"

	"github.com/wecredit/communication-sdk/internal/models/apiModels"
	services "github.com/wecredit/communication-sdk/internal/services/apiServices"
)

func TestBulkActiveIdentityMatchesCreateUniquenessBranches(t *testing.T) {
	base := apiModels.Templatedetails{
		Client:       "wecredit",
		Channel:      "RCS",
		Vendor:       "PINNACLE",
		Process:      "MARKETING",
		TemplateName: "same_name",
		IsActive:     true,
	}

	left := base
	left.AppId = "app-a"
	right := base
	right.AppId = "app-b"
	if services.BulkActiveIdentity(left) != services.BulkActiveIdentity(right) {
		t.Fatal("RCS active identity must ignore AppId so same TemplateName conflicts")
	}

	emailLeft := base
	emailLeft.Channel = "EMAIL"
	emailLeft.AppId = "app-a"
	emailRight := emailLeft
	emailRight.AppId = "app-b"
	if services.BulkActiveIdentity(emailLeft) != services.BulkActiveIdentity(emailRight) {
		t.Fatal("EMAIL active identity must ignore AppId")
	}

	pushLeft := base
	pushLeft.Channel = "PUSH"
	pushLeft.AppId = "app-a"
	pushRight := pushLeft
	pushRight.AppId = "app-b"
	if services.BulkActiveIdentity(pushLeft) != services.BulkActiveIdentity(pushRight) {
		t.Fatal("PUSH active identity must ignore AppId")
	}

	waLeft := base
	waLeft.Channel = "WHATSAPP"
	waLeft.AppId = "app-a"
	waRight := waLeft
	waRight.AppId = "app-b"
	if services.BulkActiveIdentity(waLeft) == services.BulkActiveIdentity(waRight) {
		t.Fatal("WhatsApp active identity must include AppId")
	}
}

func TestBulkTemplateDuplicateIndexReactivatesIdenticalInactiveTemplate(t *testing.T) {
	existing := apiModels.Templatedetails{
		Id: 5413, Client: "trustfin", Channel: "WHATSAPP", Vendor: "SINCH", Process: "MPOKKET_UTILITY",
		TemplateName: "mpokket_utility_var_16_dec_25", AppId: "Wecreditpd4", LanguageCode: "en_US",
	}
	older := existing
	older.Id = 4000
	index := services.NewBulkTemplateDuplicateIndex()
	index.Add(older)
	index.Add(existing)

	upload := existing
	upload.Id = 0
	upload.IsActive = true
	id, err := index.Match(upload)
	if err != nil || id != 5413 {
		t.Fatalf("Match() = %d, %v; want newest inactive id 5413", id, err)
	}

	upload.IsActive = false
	if _, err := index.Match(upload); !errors.Is(err, services.ErrTemplateDuplicate) {
		t.Fatalf("inactive upload of an inactive template: err = %v, want duplicate", err)
	}

	changed := upload
	changed.IsActive = true
	changed.Link = "https://example.com/new"
	if id, err := index.Match(changed); err != nil || id != 0 {
		t.Fatalf("changed template Match() = %d, %v; want insert", id, err)
	}
}

func TestBulkTemplateDuplicateIndexUtilityCategoryGuard(t *testing.T) {
	existing := apiModels.Templatedetails{
		Id: 5413, Client: "trustfin", Channel: "WHATSAPP", Vendor: "SINCH", Process: "MPOKKET_UTILITY",
		TemplateName: "mpokket_utility_var_16_dec_25", AppId: "Wecreditpd4", ProviderTemplateCategory: "UTILITY",
	}
	index := services.NewBulkTemplateDuplicateIndex()
	index.Add(existing)

	upload := existing
	upload.Id = 0
	upload.IsActive = true
	upload.ProviderTemplateCategory = "Utility"
	if id, err := index.Match(upload); err != nil || id != 5413 {
		t.Fatalf("mixed-case Utility: Match() = %d, %v; want reactivate 5413", id, err)
	}

	upload.ProviderTemplateCategory = "Marketing"
	if _, err := index.Match(upload); !errors.Is(err, services.ErrTemplateValidation) {
		t.Fatalf("utility template marked Marketing: err = %v, want validation error", err)
	}

	nonUtility := existing
	nonUtility.TemplateName = "mpokket_promo_01"
	index.Add(nonUtility)
	promo := nonUtility
	promo.Id = 0
	promo.IsActive = true
	promo.ProviderTemplateCategory = "MARKETING"
	if id, err := index.Match(promo); err != nil || id != 5413 {
		t.Fatalf("non-utility Marketing: Match() = %d, %v; want reactivate", id, err)
	}
}

func TestBulkTemplateDuplicateIndexActiveMatchIsDuplicate(t *testing.T) {
	active := apiModels.Templatedetails{Id: 7, Client: "trustfin", Channel: "WHATSAPP", Vendor: "SINCH", TemplateName: "t", IsActive: true}
	inactive := active
	inactive.Id = 8
	inactive.IsActive = false
	index := services.NewBulkTemplateDuplicateIndex()
	index.Add(active)
	index.Add(inactive)

	upload := active
	upload.Id = 0
	if _, err := index.Match(upload); !errors.Is(err, services.ErrTemplateDuplicate) {
		t.Fatalf("err = %v, want duplicate when an identical active template exists", err)
	}
}

func TestBulkTemplateIdentityIncludesVoiceID(t *testing.T) {
	left := apiModels.Templatedetails{Client: "zapcash", Channel: "IVR", Vendor: "PINNACLE", TemplateName: "ZapDue", VoiceId: "57965"}
	right := left
	right.VoiceId = "57966"
	if services.BulkTemplateIdentity(left) == services.BulkTemplateIdentity(right) {
		t.Fatal("templates that differ only by VoiceId must not share a duplicate identity")
	}
}
