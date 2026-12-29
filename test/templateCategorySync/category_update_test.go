package templateCategorySync_test

import (
	"reflect"
	"testing"

	"github.com/wecredit/communication-sdk/internal/services/templateCategorySync"
)

func TestComputeCategoryUpdate(t *testing.T) {
	ok := templateCategorySync.ComputeCategoryUpdate("foo_utility_v1", "UTILITY", "APPROVED")
	if !ok.IsActive || ok.Error != "" || ok.TouchCategoryOn {
		t.Fatalf("utility+UTILITY+APPROVED = %+v", ok)
	}

	mismatch := templateCategorySync.ComputeCategoryUpdate("foo_utility_v1", "MARKETING", "APPROVED")
	if mismatch.IsActive || mismatch.Error == "" || !mismatch.TouchCategoryOn {
		t.Fatalf("utility+MARKETING mismatch = %+v", mismatch)
	}
	if mismatch.ProviderCategory != "MARKETING" {
		t.Fatalf("ProviderCategory = %q, want MARKETING", mismatch.ProviderCategory)
	}

	inactive := templateCategorySync.ComputeCategoryUpdate("promo_v1", "MARKETING", "PENDING")
	if inactive.IsActive {
		t.Fatalf("PENDING should deactivate: %+v", inactive)
	}
}

func TestCategoryUpdatesMapNeverReactivates(t *testing.T) {
	approved := templateCategorySync.ComputeCategoryUpdate("promo_v1", "MARKETING", "APPROVED")
	updates := templateCategorySync.CategoryUpdatesMap(approved, nil)
	if _, ok := updates["IsActive"]; ok {
		t.Fatalf("APPROVED must not write IsActive: %#v", updates)
	}
	if updates["ProviderTemplateCategory"] != "MARKETING" {
		t.Fatalf("ProviderTemplateCategory = %v, want MARKETING", updates["ProviderTemplateCategory"])
	}

	for _, computed := range []templateCategorySync.ApplyCategoryUpdateResult{
		templateCategorySync.ComputeCategoryUpdate("promo_v1", "MARKETING", "PAUSED"),
		templateCategorySync.ComputeCategoryUpdate("foo_utility_v1", "MARKETING", "APPROVED"),
	} {
		updates := templateCategorySync.CategoryUpdatesMap(computed, nil)
		if got, ok := updates["IsActive"]; !ok || got != false {
			t.Fatalf("inactive provider result must write IsActive=false: %#v", updates)
		}
	}
}

func TestCanRestoreUtility(t *testing.T) {
	for _, tc := range []struct {
		category string
		status   string
		want     bool
	}{
		{category: " utility ", status: " approved ", want: true},
		{category: "UTILITY", status: "PENDING"},
		{category: "UTILITY", status: "PAUSED"},
		{category: "MARKETING", status: "APPROVED"},
		{category: "AUTHENTICATION", status: "APPROVED"},
	} {
		computed := templateCategorySync.ComputeCategoryUpdate("template_v1", tc.category, tc.status)
		if got := computed.CanRestoreUtility(); got != tc.want {
			t.Errorf("category %q with status %q: CanRestoreUtility() = %v, want %v", tc.category, tc.status, got, tc.want)
		}
	}
}

func TestCategoryChangedPredicate(t *testing.T) {
	cases := []struct {
		name     string
		computed templateCategorySync.ApplyCategoryUpdateResult
		wantSQL  string
	}{
		{
			name:     "approved",
			computed: templateCategorySync.ComputeCategoryUpdate("promo_v1", "MARKETING", "APPROVED"),
			wantSQL:  "(NOT (ProviderTemplateCategory <=> ?) OR NOT (Error <=> ?) OR CategoryUpdatedOn IS NOT NULL)",
		},
		{
			name:     "not approved",
			computed: templateCategorySync.ComputeCategoryUpdate("promo_v1", "MARKETING", "PAUSED"),
			wantSQL:  "(NOT (ProviderTemplateCategory <=> ?) OR NOT (Error <=> ?) OR IsActive <> 0 OR CategoryUpdatedOn IS NOT NULL)",
		},
		{
			name:     "utility drift",
			computed: templateCategorySync.ComputeCategoryUpdate("foo_utility_v1", "MARKETING", "APPROVED"),
			wantSQL:  "(NOT (ProviderTemplateCategory <=> ?) OR NOT (Error <=> ?) OR IsActive <> 0 OR CategoryUpdatedOn IS NULL)",
		},
	}

	for _, tc := range cases {
		gotSQL, gotArgs := templateCategorySync.CategoryChangedPredicate(tc.computed)
		if gotSQL != tc.wantSQL {
			t.Fatalf("%s: sql = %q, want %q", tc.name, gotSQL, tc.wantSQL)
		}
		wantArgs := []interface{}{tc.computed.ProviderCategory, tc.computed.Error}
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Fatalf("%s: args = %#v, want %#v", tc.name, gotArgs, wantArgs)
		}
	}
}

func TestParseVendorPanelsJSON(t *testing.T) {
	t.Parallel()
	raw := `[
		{"api_source":"times","base_url":"https://wecredit1.timespanel.in","api_id":"tok1"},
		{"api_source":"pinnacle","base_url":"https://partnersv1.pinbot.ai/v3","api_id":"1000"}
	]`
	panels, err := templateCategorySync.ParseVendorPanelsJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(panels) != 2 {
		t.Fatalf("len=%d", len(panels))
	}
	if panels[0].ApiSource != "times" || panels[0].BaseURL == "" || panels[0].ApiID != "tok1" {
		t.Fatalf("times panel = %+v", panels[0])
	}
	if panels[1].ApiSource != "pinnacle" {
		t.Fatalf("pinnacle panel = %+v", panels[1])
	}
}

func TestParseVendorPanelsJSONInvalid(t *testing.T) {
	t.Parallel()
	_, err := templateCategorySync.ParseVendorPanelsJSON(`{not-json`)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestMissingTemplateNames(t *testing.T) {
	local := map[string]struct{}{
		"w6_branch_utility_21_july_02": {},
		"w6_branch_utility_21_july_03": {},
		"present":                      {},
	}
	pending := map[string]templateCategorySync.TemplateCategoryRow{
		"present": {Name: "present", Category: "UTILITY", Status: "APPROVED"},
	}

	got := templateCategorySync.MissingTemplateNames(local, pending)
	want := []string{"w6_branch_utility_21_july_02", "w6_branch_utility_21_july_03"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("missing names = %#v, want %#v", got, want)
	}
}
