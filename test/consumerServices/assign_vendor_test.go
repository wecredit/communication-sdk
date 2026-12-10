package consumerServices_test

import (
	"testing"

	consumerServices "github.com/wecredit/communication-sdk/internal/services/consumerServices"
	"github.com/wecredit/communication-sdk/sdk/models/sdkModels"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

func TestAssignVendorEmptyPushDefaultsToFCM(t *testing.T) {
	data := sdkModels.CommApiRequestBody{
		Client:  "zapcash",
		Channel: variables.PUSH,
		CommId:  "comm-1",
	}
	if !consumerServices.AssignVendor(&data) {
		t.Fatal("AssignVendor returned false for empty-vendor PUSH")
	}
	if data.Vendor != variables.FCM {
		t.Fatalf("Vendor = %q, want FCM", data.Vendor)
	}
}

func TestAssignVendorEmptyEmailStillDefaultsToSINCH(t *testing.T) {
	data := sdkModels.CommApiRequestBody{
		Client:  "wecredit",
		Channel: variables.Email,
		CommId:  "comm-2",
	}
	if !consumerServices.AssignVendor(&data) {
		t.Fatal("AssignVendor returned false for empty-vendor Email")
	}
	if data.Vendor != variables.SINCH {
		t.Fatalf("Vendor = %q, want SINCH", data.Vendor)
	}
}

func TestAssignVendorTrustfinWhatsappRejectsNonSinch(t *testing.T) {
	rejected := sdkModels.CommApiRequestBody{
		Client:  variables.TrustFin,
		Channel: variables.WhatsApp,
		Vendor:  variables.TIMES,
		CommId:  "tf-wa-times",
	}
	if consumerServices.AcceptAssignedVendorForTest(&rejected) {
		t.Fatal("Trustfin WhatsApp must reject TIMES")
	}

	accepted := sdkModels.CommApiRequestBody{
		Client:  variables.TrustFin,
		Channel: variables.WhatsApp,
		Vendor:  variables.SINCH,
		CommId:  "tf-wa-sinch",
	}
	if !consumerServices.AcceptAssignedVendorForTest(&accepted) {
		t.Fatal("Trustfin WhatsApp must accept SINCH")
	}
}
