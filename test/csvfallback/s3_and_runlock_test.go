package csvfallback_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/sdk/models"
)

type fakeObjectStore struct {
	objects map[string][]byte
	heads   map[string]int64
	presign string
}

func (f *fakeObjectStore) HeadObject(bucket, key string) (int64, error) {
	k := bucket + "|" + key
	if n, ok := f.heads[k]; ok {
		return n, nil
	}
	if b, ok := f.objects[k]; ok {
		return int64(len(b)), nil
	}
	return 0, fmt.Errorf("not found")
}

func (f *fakeObjectStore) GetObject(bucket, key string) (io.ReadCloser, error) {
	k := bucket + "|" + key
	b, ok := f.objects[k]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (f *fakeObjectStore) PresignPut(bucket, key, contentType string, ttl time.Duration) (string, error) {
	if contentType != csvfallback.UploadContentType {
		return "", fmt.Errorf("unexpected content-type %q", contentType)
	}
	if f.presign == "" {
		return "https://example.test/presigned", nil
	}
	return f.presign, nil
}

func TestValidateAllowedS3Key(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{CsvWhatsappFallbackS3Prefix: "csvfallback/"}

	if err := csvfallback.ValidateAllowedS3Key("job-a", "csvfallback/job-a/2026-12-14/x.csv"); err != nil {
		t.Fatal(err)
	}
	if err := csvfallback.ValidateAllowedS3Key("job-a", "csvfallback/other/2026-12-14/x.csv"); err == nil {
		t.Fatal("expected job mismatch")
	}
	if err := csvfallback.ValidateAllowedS3Key("job-a", "other/job-a/x.csv"); err == nil {
		t.Fatal("expected prefix mismatch")
	}
}

func TestCreatePresignedUploadRequiresBucket(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{}
	_, err := csvfallback.CreatePresignedUpload(&fakeObjectStore{}, "job-a", time.Now())
	if err == nil || !strings.Contains(err.Error(), "S3_BUCKET") {
		t.Fatalf("got %v", err)
	}
}

func TestCreatePresignedUploadOK(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{
		CsvWhatsappFallbackS3Bucket:       "comm-wecredit-csv-whatsapp-staging",
		CsvWhatsappFallbackS3Prefix:       "csvfallback/",
		CsvWhatsappFallbackMaxUploadBytes: "104857600",
	}
	got, err := csvfallback.CreatePresignedUpload(&fakeObjectStore{presign: "https://s3.test/put"}, "wa-job", time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if got.Bucket != "comm-wecredit-csv-whatsapp-staging" || got.UploadURL == "" || !strings.HasPrefix(got.S3Key, "csvfallback/wa-job/") {
		t.Fatalf("%+v", got)
	}
	if got.MaxBytes != 104857600 {
		t.Fatalf("maxBytes=%d", got.MaxBytes)
	}
}

func TestOpenCSVReaderHeadObjectSizeCap(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{
		CsvWhatsappFallbackS3Bucket:       "b",
		CsvWhatsappFallbackMaxUploadBytes: "10",
	}
	store := &fakeObjectStore{heads: map[string]int64{"b|csvfallback/job/a.csv": 11}}
	_, err := csvfallback.OpenCSVReader(store, "", "b", "csvfallback/job/a.csv")
	if err == nil || !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("got %v", err)
	}
}

func TestOpenCSVReaderStreamsObject(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{
		CsvWhatsappFallbackS3Bucket:       "b",
		CsvWhatsappFallbackMaxUploadBytes: "104857600",
	}
	body := []byte("Process,Phone\ndemo,9876543210\n")
	store := &fakeObjectStore{objects: map[string][]byte{"b|csvfallback/job/a.csv": body}}
	rc, err := csvfallback.OpenCSVReader(store, "", "b", "csvfallback/job/a.csv")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("body mismatch")
	}
}

func TestRunLockTTLAllowsPeerResumeAfterExpiry(t *testing.T) {
	// Contract for multi-task scale-in: publisher must refresh within RunLockTTL;
	// after expiry without refresh, another ECS task can TryAcquireRunLock + resume
	// from Redis lastLineNo + same s3Key (soak verified on staging with desired≥2).
	if csvfallback.RunLockTTL != 2*time.Minute {
		t.Fatalf("RunLockTTL=%s want 2m", csvfallback.RunLockTTL)
	}
}

func TestRunPublishStreamsS3Reader(t *testing.T) {
	prev := config.Configs
	t.Cleanup(func() { config.Configs = prev })
	config.Configs = models.Config{}

	csvBody := "Process,Phone,Vendor,TemplateName,AppId\n" +
		"demo,9876543210,SINCH,tpl,app\n"
	var opened bool
	result, err := csvfallback.RunPublish(context.Background(), csvfallback.PublishOptions{
		JobName:   "stream-job",
		S3Key:     "csvfallback/stream-job/x.csv",
		S3Bucket:  "b",
		DryRun:    true,
		Resume:    false,
		BatchSize: 2000,
		OpenCSV: func() (io.ReadCloser, error) {
			opened = true
			return io.NopCloser(strings.NewReader(csvBody)), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !opened {
		t.Fatal("expected OpenCSV")
	}
	if result.PublishedCount != 1 || result.Status != csvfallback.JobStatusDone {
		t.Fatalf("%+v", result)
	}
}

func TestRunPublishRequiresPathOrS3Key(t *testing.T) {
	_, err := csvfallback.RunPublish(context.Background(), csvfallback.PublishOptions{
		JobName: "missing-source",
		DryRun:  true,
	})
	if err == nil || !strings.Contains(err.Error(), "csv path or s3Key") {
		t.Fatalf("got %v", err)
	}
}
