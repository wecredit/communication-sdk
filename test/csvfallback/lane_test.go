package csvfallback_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/sdk/models"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

func TestResolveLaneDefaultsAndRejects(t *testing.T) {
	lane, err := csvfallback.ResolveLane("")
	if err != nil || lane.ID != csvfallback.LaneWeCreditWhatsapp {
		t.Fatalf("blank lane want wecredit-whatsapp got %+v err=%v", lane, err)
	}
	if _, err := csvfallback.ResolveLane("nope"); err == nil {
		t.Fatal("expected unsupported lane error")
	}
	if _, err := csvfallback.ResolveLane("zapcash-sms"); err == nil {
		t.Fatal("ZapCash does not send SMS; zapcash-sms must stay unregistered")
	}
}

func TestResolveStartLaneReusesStoredLane(t *testing.T) {
	lane, err := csvfallback.ResolveStartLane("", csvfallback.LaneZapCashRCS)
	if err != nil || lane.ID != csvfallback.LaneZapCashRCS {
		t.Fatalf("blank resume want stored zapcash-rcs got %+v err=%v", lane, err)
	}
	lane, err = csvfallback.ResolveStartLane("", "")
	if err != nil || lane.ID != csvfallback.LaneWeCreditWhatsapp {
		t.Fatalf("legacy blank job want wecredit-whatsapp got %+v err=%v", lane, err)
	}
	if _, err := csvfallback.ResolveStartLane(csvfallback.LaneWeCreditWhatsapp, csvfallback.LaneZapCashRCS); err == nil {
		t.Fatal("expected mismatch when request lane differs from stored lane")
	}
}

func TestZapCashLanesCoverCollectionChannels(t *testing.T) {
	want := map[string]string{
		csvfallback.LaneZapCashWhatsapp: variables.WhatsApp,
		csvfallback.LaneZapCashRCS:      variables.RCS,
		csvfallback.LaneZapCashPush:     variables.PUSH,
		csvfallback.LaneZapCashIVR:      variables.IVR,
	}
	for id, channel := range want {
		lane, err := csvfallback.ResolveLane(id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if lane.Client != variables.ZapCash || lane.Channel != channel || lane.CutoffHour != 21 || !lane.IsZapCash() {
			t.Fatalf("%s: %+v", id, lane)
		}
		if lane.AsyncChannel != id || lane.AuditTable() != "CsvZapcashFallbackAudit" {
			t.Fatalf("%s async/audit: %+v table=%s", id, lane, lane.AuditTable())
		}
		got, ok := csvfallback.LaneFromPayload("ZapCash", strings.ToLower(channel))
		if !ok || got.ID != id {
			t.Fatalf("payload %s → %+v ok=%v", channel, got, ok)
		}
	}
	if _, ok := csvfallback.LaneFromPayload(variables.ZapCash, variables.SMS); ok {
		t.Fatal("zapcash SMS payload must not map to a CSV lane")
	}
}

func TestPastLaneCutoffHours(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	wa := csvfallback.MustLane(csvfallback.LaneWeCreditWhatsapp)
	zc := csvfallback.MustLane(csvfallback.LaneZapCashIVR)
	at20 := time.Date(2026, 12, 17, 20, 0, 0, 0, loc)
	at21 := time.Date(2026, 12, 17, 21, 0, 0, 0, loc)
	if !csvfallback.PastLaneCutoff(wa, at20) {
		t.Fatal("WA should pause at 20:00 IST")
	}
	if csvfallback.PastLaneCutoff(zc, at20) {
		t.Fatal("ZapCash should still publish at 20:00 IST")
	}
	if !csvfallback.PastLaneCutoff(zc, at21) {
		t.Fatal("ZapCash should pause at 21:00 IST")
	}
}

func TestStreamRowsZapCashAndSMSSchemas(t *testing.T) {
	smsCSV := "Process,Phone,Vendor,TemplateReference\ndemo,9876543210,SINCH,123\n"
	var smsRows []csvfallback.Row
	if err := csvfallback.StreamRowsForSchema(strings.NewReader(smsCSV), 0, csvfallback.SchemaMarketingSMS, func(r csvfallback.Row) error {
		smsRows = append(smsRows, r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(smsRows) != 1 || smsRows[0].SkipReason != "" || smsRows[0].TemplateReference != "123" {
		t.Fatalf("sms rows: %+v", smsRows)
	}

	zcCSV := "Phone,Stage,ApplicationNumber,DeviceTokens\n9876543210,12.01,APP-1,tok-a| tok-b;;tok-c\n"
	var zcRows []csvfallback.Row
	if err := csvfallback.StreamRowsForSchema(strings.NewReader(zcCSV), 0, csvfallback.SchemaZapCash, func(r csvfallback.Row) error {
		zcRows = append(zcRows, r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(zcRows) != 1 || zcRows[0].SkipReason != "" || zcRows[0].Stage != 12.01 || zcRows[0].CollectionSlot != "slot-1" {
		t.Fatalf("zapcash rows: %+v", zcRows)
	}
	if got := strings.Join(zcRows[0].DeviceTokens, ","); got != "tok-a,tok-b,tok-c" {
		t.Fatalf("device tokens: %q", got)
	}
}

func TestZapCashRowNeedsPaymentLink(t *testing.T) {
	cases := []struct {
		channel string
		stage   float64
		want    bool
	}{
		{variables.WhatsApp, 11, true},
		{variables.RCS, 12.3, true},
		{variables.RCS, 13, true},
		{variables.WhatsApp, 10.5, false},
		{variables.PUSH, 12, false},
		{variables.IVR, 12, false},
	}
	for _, c := range cases {
		if got := csvfallback.ZapCashRowNeedsPaymentLink(c.channel, c.stage); got != c.want {
			t.Fatalf("%s %.2f got %v want %v", c.channel, c.stage, got, c.want)
		}
	}
}

func TestRunPublishZapCashSkipsUnsendableRows(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{}

	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Date(2026, 12, 18, 10, 0, 0, 0, loc) }
	run := func(laneID, body string) csvfallback.PublishResult {
		t.Helper()
		result, err := csvfallback.RunPublish(context.Background(), csvfallback.PublishOptions{
			JobName:   "zc-" + laneID,
			S3Key:     "csvfallback/zc/x.csv",
			S3Bucket:  "b",
			DryRun:    true,
			BatchSize: 2000,
			Lane:      csvfallback.MustLane(laneID),
			Now:       now,
			OpenCSV: func() (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader(body)), nil
			},
		})
		if err != nil {
			t.Fatalf("%s: %v", laneID, err)
		}
		return result
	}

	rcs := run(csvfallback.LaneZapCashRCS, "Phone,Stage,PaymentLink\n9876543210,12,https://pay.example/a\n9876543211,12,\n9876543212,5,\n")
	if rcs.PublishedCount != 2 || rcs.SkippedCount != 1 {
		t.Fatalf("rcs: %+v", rcs)
	}
	push := run(csvfallback.LaneZapCashPush, "Phone,Stage,DeviceTokens\n9876543210,12,tok-a\n9876543211,12,\n")
	if push.PublishedCount != 1 || push.SkippedCount != 1 {
		t.Fatalf("push: %+v", push)
	}
	ivr := run(csvfallback.LaneZapCashIVR, "Phone,Stage\n9876543210,12\n")
	if ivr.PublishedCount != 1 || ivr.SkippedCount != 0 {
		t.Fatalf("ivr: %+v", ivr)
	}
}

func TestLaneFromQueueURL(t *testing.T) {
	prev := config.Configs
	defer func() { config.Configs = prev }()
	config.Configs = models.Config{
		AwsWeCreditCsvSmsQueueUrl:      "https://sqs.example/wc-csv-sms",
		AwsTrustfinCsvWhatsappQueueUrl: "https://sqs.example/tf-csv-wa",
		AwsZapCashCsvRcsQueueUrl:       "https://sqs.example/zc-csv-rcs",
		AwsZapCashCsvPushQueueUrl:      "https://sqs.example/zc-csv-push",
	}
	lane, ok := csvfallback.LaneFromQueueURL("https://sqs.example/tf-csv-wa")
	if !ok || lane.ID != csvfallback.LaneTrustfinWhatsapp {
		t.Fatalf("got %+v ok=%v", lane, ok)
	}
	lane, ok = csvfallback.LaneFromQueueURL("https://sqs.example/zc-csv-push")
	if !ok || lane.ID != csvfallback.LaneZapCashPush {
		t.Fatalf("got %+v ok=%v", lane, ok)
	}
	if _, ok := csvfallback.LaneFromQueueURL("https://sqs.example/other"); ok {
		t.Fatal("expected miss")
	}
}
