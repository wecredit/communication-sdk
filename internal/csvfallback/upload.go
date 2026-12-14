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

// AbsoluteUploadDir returns the cleaned absolute upload directory.
// When the directory already exists, symlinks are resolved so path checks match
// EvalSymlinks on CSV files (macOS /var → /private/var).
func AbsoluteUploadDir() (string, error) {
	abs, err := filepath.Abs(UploadDir())
	if err != nil {
		return "", fmt.Errorf("resolve upload dir: %w", err)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func pathEscapesDir(dir, candidate string) bool {
	rel, err := filepath.Rel(dir, candidate)
	if err != nil {
		return true
	}
	return rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// resolvePathPreferEval cleans path and EvalSymlinks when possible. If the leaf
// does not exist yet, still resolves existing parents so macOS /var → /private/var
// matches AbsoluteUploadDir before the escape check.
func resolvePathPreferEval(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	dir, base := filepath.Dir(path), filepath.Base(path)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolvedDir, base)
	}
	return path
}

// ResolveAllowedCSVPath requires csvPath to resolve under UploadDir (no host-path escape).
// Relative paths are joined under UploadDir. Absolute paths outside UploadDir are rejected.
// Missing files return a multi-task / shared-storage hint (ephemeral /tmp is task-local).
func ResolveAllowedCSVPath(csvPath string) (string, error) {
	csvPath = strings.TrimSpace(csvPath)
	if csvPath == "" {
		return "", fmt.Errorf("csvPath is required")
	}
	uploadDir, err := AbsoluteUploadDir()
	if err != nil {
		return "", err
	}
	var abs string
	if filepath.IsAbs(csvPath) {
		abs, err = filepath.Abs(csvPath)
	} else {
		abs, err = filepath.Abs(filepath.Join(uploadDir, csvPath))
	}
	if err != nil {
		return "", fmt.Errorf("resolve csvPath: %w", err)
	}
	abs = resolvePathPreferEval(abs)
	if pathEscapesDir(uploadDir, abs) {
		return "", fmt.Errorf("csvPath must be under upload dir %s", uploadDir)
	}
	// Resolve the file symlink so UploadDir/link → /outside/file.csv cannot escape.
	// uploadDir is already EvalSymlinks'd via AbsoluteUploadDir when the dir exists.
	realAbs, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf(
			"csvPath not readable on this SDK task (multipart CSV is task-local under %s; pin to one task, shared UploadDir/EFS, or Monday S3): %w",
			uploadDir, err,
		)
	}
	realAbs = filepath.Clean(realAbs)
	if pathEscapesDir(uploadDir, realAbs) {
		return "", fmt.Errorf("csvPath must be under upload dir %s", uploadDir)
	}
	return realAbs, nil
}

// StoreableCSVPath returns a Redis-friendly path relative to UploadDir when possible
// so a shared mount at the same UploadDir can resume across tasks.
func StoreableCSVPath(absPath string) string {
	absPath = strings.TrimSpace(absPath)
	if absPath == "" {
		return ""
	}
	uploadDir, err := AbsoluteUploadDir()
	if err != nil {
		return absPath
	}
	abs, err := filepath.Abs(absPath)
	if err != nil {
		return absPath
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	if pathEscapesDir(uploadDir, abs) {
		return abs
	}
	rel, err := filepath.Rel(uploadDir, abs)
	if err != nil {
		return abs
	}
	return rel
}

// SameCSVFile reports whether two paths (absolute or UploadDir-relative) refer to the same file.
func SameCSVFile(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	absA, errA := ResolveAllowedCSVPath(a)
	absB, errB := ResolveAllowedCSVPath(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return absA == absB
}

// SaveUpload streams src to a unique {uploadDir}/{jobName}.{uuid}.csv.
// The final path is never shared across uploads, so a rejected concurrent upload
// cannot replace the CSV an accepted / running job opens or resumes.
// Enforces maxBytes; returns the final absolute path and bytes written.
func SaveUpload(jobName string, src io.Reader, maxBytes int64) (string, int64, error) {
	jobName = SanitizeJobName(jobName)
	if maxBytes <= 0 {
		maxBytes = DefaultMaxUploadBytes
	}
	dir, err := AbsoluteUploadDir()
	if err != nil {
		return "", 0, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", 0, fmt.Errorf("create upload dir: %w", err)
	}
	uploadID := uuid.NewString()
	finalPath := filepath.Join(dir, fmt.Sprintf("%s.%s.csv", jobName, uploadID))
	partialPath := finalPath + ".partial"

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
