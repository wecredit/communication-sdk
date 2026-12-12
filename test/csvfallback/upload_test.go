package csvfallback_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/sdk/models"
)

func TestSaveUploadEnforcesMaxBytes(t *testing.T) {
	dir := t.TempDir()
	config.Configs = models.Config{
		CsvWhatsappFallbackUploadDir: dir,
	}

	payload := bytes.Repeat([]byte("a"), 100)
	_, _, err := csvfallback.SaveUpload("job-a", bytes.NewReader(payload), 50)
	if err == nil || !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("expected max size error, got %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "job-a.") {
			t.Fatalf("partial/final file should not remain after reject: %s", e.Name())
		}
	}
}

func TestSaveUploadWritesFinalFile(t *testing.T) {
	dir := t.TempDir()
	config.Configs = models.Config{
		CsvWhatsappFallbackUploadDir: dir,
	}

	payload := []byte("Process,Phone\ndemo,9876543210\n")
	path, written, err := csvfallback.SaveUpload("wa-fallback-1", bytes.NewReader(payload), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if written != int64(len(payload)) {
		t.Fatalf("written=%d want %d", written, len(payload))
	}
	base := filepath.Base(path)
	if !strings.HasPrefix(base, "wa-fallback-1.") || !strings.HasSuffix(base, ".csv") {
		t.Fatalf("expected unique wa-fallback-1.<uuid>.csv path, got %s", base)
	}
	if base == "wa-fallback-1.csv" {
		t.Fatal("upload must not use a shared final path")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("file mismatch")
	}

	path2, _, err := csvfallback.SaveUpload("wa-fallback-1", bytes.NewReader(payload), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if path == path2 {
		t.Fatal("concurrent same-job uploads must not share a final path")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("first upload must remain after second: %v", err)
	}
}
