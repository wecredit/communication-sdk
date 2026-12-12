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
	if _, err := os.Stat(filepath.Join(dir, "job-a.csv")); !os.IsNotExist(err) {
		t.Fatalf("partial/final file should not remain after reject: %v", err)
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
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("file mismatch")
	}
}
