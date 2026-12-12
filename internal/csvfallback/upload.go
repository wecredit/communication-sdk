package csvfallback

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/wecredit/communication-sdk/config"
)

const (
	// DefaultMaxUploadBytes is 100 MiB — sized for ~4 lakh audience rows with typical columns.
	DefaultMaxUploadBytes int64 = 100 * 1024 * 1024
	defaultUploadDir            = "/tmp/csv-whatsapp-fallback"
)

// MaxUploadBytes returns the configured multipart cap (bytes).
func MaxUploadBytes() int64 {
	raw := strings.TrimSpace(config.Configs.CsvWhatsappFallbackMaxUploadBytes)
	if raw == "" {
		return DefaultMaxUploadBytes
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return DefaultMaxUploadBytes
	}
	return n
}

// UploadDir returns the directory used for stored CSV uploads.
func UploadDir() string {
	dir := strings.TrimSpace(config.Configs.CsvWhatsappFallbackUploadDir)
	if dir == "" {
		return defaultUploadDir
	}
	return dir
}

// SaveUpload streams src to {uploadDir}/{jobName}.csv (finalize via rename).
// Uses a unique partial path so concurrent same-job uploads cannot truncate each other.
// Enforces maxBytes; returns the final path and bytes written.
func SaveUpload(jobName string, src io.Reader, maxBytes int64) (string, int64, error) {
	jobName = SanitizeJobName(jobName)
	if maxBytes <= 0 {
		maxBytes = DefaultMaxUploadBytes
	}
	dir := UploadDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", 0, fmt.Errorf("create upload dir: %w", err)
	}
	finalPath := filepath.Join(dir, jobName+".csv")
	partialPath := filepath.Join(dir, fmt.Sprintf("%s.%s.csv.partial", jobName, uuid.NewString()))

	f, err := os.OpenFile(partialPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		return "", 0, fmt.Errorf("open upload file: %w", err)
	}

	limited := &io.LimitedReader{R: src, N: maxBytes + 1}
	written, copyErr := io.Copy(f, limited)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(partialPath)
		return "", written, fmt.Errorf("write upload: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(partialPath)
		return "", written, fmt.Errorf("close upload: %w", closeErr)
	}
	if written > maxBytes {
		_ = os.Remove(partialPath)
		return "", written, fmt.Errorf("upload exceeds max size of %d bytes", maxBytes)
	}
	if err := os.Rename(partialPath, finalPath); err != nil {
		_ = os.Remove(partialPath)
		return "", written, fmt.Errorf("finalize upload: %w", err)
	}
	return finalPath, written, nil
}
