package csvfallback_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/sdk/models"
)

func TestResolveAllowedCSVPathRejectsOutsideUploadDir(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secrets.csv")
	if err := os.WriteFile(outside, []byte("Process,Phone\ndemo,9876543210\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config.Configs = models.Config{CsvWhatsappFallbackUploadDir: dir}

	_, err := csvfallback.ResolveAllowedCSVPath(outside)
	if err == nil || !strings.Contains(err.Error(), "must be under upload dir") {
		t.Fatalf("expected upload-dir rejection, got %v", err)
	}
}

func TestResolveAllowedCSVPathRejectsSymlinkOutsideUploadDir(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secrets.csv")
	if err := os.WriteFile(outside, []byte("Process,Phone\ndemo,9876543210\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "escape.csv")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	config.Configs = models.Config{CsvWhatsappFallbackUploadDir: dir}

	_, err := csvfallback.ResolveAllowedCSVPath(link)
	if err == nil || !strings.Contains(err.Error(), "must be under upload dir") {
		t.Fatalf("expected symlink escape rejection, got %v", err)
	}
}

func TestResolveAllowedCSVPathAcceptsRelativeUnderUploadDir(t *testing.T) {
	dir := t.TempDir()
	config.Configs = models.Config{CsvWhatsappFallbackUploadDir: dir}
	payload := []byte("Process,Phone\ndemo,9876543210\n")
	if err := os.WriteFile(filepath.Join(dir, "job-a.csv"), payload, 0o600); err != nil {
		t.Fatal(err)
	}

	abs, err := csvfallback.ResolveAllowedCSVPath("job-a.csv")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(abs) != "job-a.csv" {
		t.Fatalf("abs=%s", abs)
	}
	if stored := csvfallback.StoreableCSVPath(abs); stored != "job-a.csv" {
		t.Fatalf("stored=%q want job-a.csv", stored)
	}
}

func TestClampBatchSize(t *testing.T) {
	if got := csvfallback.ClampBatchSize(0); got != csvfallback.MaxBatchSize {
		t.Fatalf("default got %d want %d", got, csvfallback.MaxBatchSize)
	}
	if got := csvfallback.ClampBatchSize(csvfallback.MaxBatchSize + 1); got != csvfallback.MaxBatchSize {
		t.Fatalf("cap got %d", got)
	}
	if got := csvfallback.ClampBatchSize(100); got != 100 {
		t.Fatalf("passthrough got %d", got)
	}
}

func TestRefuseDoneRestart(t *testing.T) {
	if !csvfallback.RefuseDoneRestart(csvfallback.JobStatusDone, true) {
		t.Fatal("DONE+resume must refuse")
	}
	if csvfallback.RefuseDoneRestart(csvfallback.JobStatusDone, false) {
		t.Fatal("DONE+resume=false must allow restart")
	}
	if csvfallback.RefuseDoneRestart(csvfallback.JobStatusPaused, true) {
		t.Fatal("PAUSED+resume must allow")
	}
}

func TestPastWeCreditWhatsappCutoff(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	before := time.Date(2026, 12, 12, 19, 59, 0, 0, loc)
	at := time.Date(2026, 12, 12, 20, 0, 0, 0, loc)
	if csvfallback.PastWeCreditWhatsappCutoff(before) {
		t.Fatal("19:59 IST must not be past cutoff")
	}
	if !csvfallback.PastWeCreditWhatsappCutoff(at) {
		t.Fatal("20:00 IST must be past cutoff")
	}
}

func TestRunPublishPausesFinalPartialBatchAtCutoff(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	dir := t.TempDir()
	config.Configs = models.Config{CsvWhatsappFallbackUploadDir: dir}

	var body bytes.Buffer
	body.WriteString("Process,Phone,Vendor,TemplateName,AppId\n")
	// Fewer rows than BatchSize so only the final flush would publish.
	// Full identity (vendor+template+app) skips catalog — unit tests have no snapshot.
	for i := 0; i < 3; i++ {
		body.WriteString("demo,9876543210,SINCH,tmpl,app\n")
	}
	path := filepath.Join(dir, "cutoff-job.csv")
	if err := os.WriteFile(path, body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	result, err := csvfallback.RunPublish(context.Background(), csvfallback.PublishOptions{
		CSVPath:   path,
		JobName:   "cutoff-job",
		QueueURL:  "https://sqs.example/cutoff",
		SQS:       &sqs.SQS{}, // The publisher must pause without attempting a send.
		BatchSize: 100,
		Now: func() time.Time {
			checks++
			if checks == 1 {
				return time.Date(2026, 12, 12, 19, 59, 59, 0, loc)
			}
			return time.Date(2026, 12, 12, 20, 0, 0, 0, loc)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != csvfallback.JobStatusPaused {
		t.Fatalf("status=%s want PAUSED", result.Status)
	}
	if result.PublishedCount != 0 {
		t.Fatalf("published=%d want 0 (final partial must not flush past cutoff)", result.PublishedCount)
	}
}
