package csvfallback

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/google/uuid"
	"github.com/wecredit/communication-sdk/config"
)

const (
	// UploadContentType is locked for browser PUT + Head/Get consistency.
	UploadContentType = "text/csv"
	presignTTL        = 15 * time.Minute
	defaultS3Prefix   = "csvfallback/"
)

// ObjectStore is the S3 surface used by CSV fallback (testable).
type ObjectStore interface {
	HeadObject(bucket, key string) (sizeBytes int64, err error)
	GetObject(bucket, key string) (body io.ReadCloser, err error)
	PresignPut(bucket, key, contentType string, ttl time.Duration) (url string, err error)
}

// S3ObjectStore wraps aws-sdk-go v1 S3.
type S3ObjectStore struct {
	Client *s3.S3
}

func (s S3ObjectStore) HeadObject(bucket, key string) (int64, error) {
	if s.Client == nil {
		return 0, fmt.Errorf("s3 client not initialized")
	}
	out, err := s.Client.HeadObject(&s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return 0, fmt.Errorf("s3 HeadObject: %w", err)
	}
	if out == nil || out.ContentLength == nil {
		return 0, fmt.Errorf("s3 HeadObject missing ContentLength")
	}
	return *out.ContentLength, nil
}

func (s S3ObjectStore) GetObject(bucket, key string) (io.ReadCloser, error) {
	if s.Client == nil {
		return nil, fmt.Errorf("s3 client not initialized")
	}
	out, err := s.Client.GetObject(&s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("s3 GetObject: %w", err)
	}
	if out == nil || out.Body == nil {
		return nil, fmt.Errorf("s3 GetObject empty body")
	}
	return out.Body, nil
}

func (s S3ObjectStore) PresignPut(bucket, key, contentType string, ttl time.Duration) (string, error) {
	if s.Client == nil {
		return "", fmt.Errorf("s3 client not initialized")
	}
	if ttl <= 0 {
		ttl = presignTTL
	}
	req, _ := s.Client.PutObjectRequest(&s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(key),
		ContentType: aws.String(contentType),
	})
	url, err := req.Presign(ttl)
	if err != nil {
		return "", fmt.Errorf("s3 PresignPut: %w", err)
	}
	return url, nil
}

// S3BucketEnvName is the ENV operators set for the shared CSV fallback bucket.
const S3BucketEnvName = "CSV_FALLBACK_S3_BUCKET"

// FallbackS3Bucket returns CSV_FALLBACK_S3_BUCKET, else the legacy CSV_WHATSAPP_FALLBACK_S3_BUCKET.
func FallbackS3Bucket() string {
	if b := strings.TrimSpace(config.Configs.CsvFallbackS3Bucket); b != "" {
		return b
	}
	return strings.TrimSpace(config.Configs.CsvWhatsappFallbackS3Bucket)
}

// FallbackS3Prefix returns configured prefix ending with /.
func FallbackS3Prefix() string {
	prefix := strings.TrimSpace(config.Configs.CsvWhatsappFallbackS3Prefix)
	if prefix == "" {
		prefix = defaultS3Prefix
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return prefix
}

// LaneS3Prefix returns {prefix}{lane}/, the lane's folder in the shared bucket.
func LaneS3Prefix(lane Lane) string {
	return FallbackS3Prefix() + lane.ID + "/"
}

// BuildUploadS3Key builds csvfallback/{lane}/{job}/{YYYY-MM-DD}/{uuid}.csv under the configured prefix.
func BuildUploadS3Key(lane Lane, jobName string, now time.Time) (string, error) {
	jobName, err := ValidateJobName(jobName)
	if err != nil {
		return "", err
	}
	if now.IsZero() {
		now = time.Now()
	}
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		loc = time.FixedZone("IST", 5*3600+30*60)
	}
	day := now.In(loc).Format("2006-01-02")
	return LaneS3Prefix(lane) + jobName + "/" + day + "/" + uuid.NewString() + ".csv", nil
}

// ValidateAllowedS3Key ensures key is under the lane folder and the jobName path segment.
// WeCredit WhatsApp also accepts pre-lane {prefix}{job}/ keys still held in Redis job state.
func ValidateAllowedS3Key(lane Lane, jobName, key string) error {
	jobName, err := ValidateJobName(jobName)
	if err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("s3Key is required")
	}
	if strings.Contains(key, "..") {
		return fmt.Errorf("s3Key must not contain ..")
	}
	prefix := FallbackS3Prefix()
	if !strings.HasPrefix(key, prefix) {
		return fmt.Errorf("s3Key must start with %s", prefix)
	}
	want := LaneS3Prefix(lane) + jobName + "/"
	legacy := lane.ID == LaneWeCreditWhatsapp && !isLaneID(jobName) &&
		strings.HasPrefix(key, prefix+jobName+"/")
	if !strings.HasPrefix(key, want) && !legacy {
		return fmt.Errorf("s3Key must be under %s for this job", want)
	}
	if !strings.HasSuffix(strings.ToLower(key), ".csv") {
		return fmt.Errorf("s3Key must end with .csv")
	}
	return nil
}

// CreateUploadResult is returned by create-csv-whatsapp-fallback-upload.
type CreateUploadResult struct {
	JobName   string    `json:"jobName"`
	Bucket    string    `json:"bucket"`
	S3Key     string    `json:"s3Key"`
	UploadURL string    `json:"uploadUrl"`
	ExpiresAt time.Time `json:"expiresAt"`
	MaxBytes  int64     `json:"maxBytes"`
}

// CreatePresignedUpload builds a PUT URL for the browser (15 min TTL, text/csv).
// laneID defaults to wecredit-whatsapp when blank.
func CreatePresignedUpload(store ObjectStore, jobName string, now time.Time) (CreateUploadResult, error) {
	return CreatePresignedUploadForLane(store, LaneWeCreditWhatsapp, jobName, now)
}

// CreatePresignedUploadForLane builds a PUT URL for a specific CSV lane.
func CreatePresignedUploadForLane(store ObjectStore, laneID, jobName string, now time.Time) (CreateUploadResult, error) {
	var out CreateUploadResult
	lane, err := ResolveLane(laneID)
	if err != nil {
		return out, err
	}
	bucket := FallbackS3Bucket()
	if bucket == "" {
		return out, fmt.Errorf("%s is required", S3BucketEnvName)
	}
	if store == nil {
		return out, fmt.Errorf("s3 client not initialized")
	}
	jobName, err = ValidateJobName(jobName)
	if err != nil {
		return out, err
	}
	key, err := BuildUploadS3Key(lane, jobName, now)
	if err != nil {
		return out, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	expires := now.Add(presignTTL)
	url, err := store.PresignPut(bucket, key, UploadContentType, presignTTL)
	if err != nil {
		return out, err
	}
	return CreateUploadResult{
		JobName:   jobName,
		Bucket:    bucket,
		S3Key:     key,
		UploadURL: url,
		ExpiresAt: expires,
		MaxBytes:  MaxUploadBytes(),
	}, nil
}

// OpenCSVReader opens a local path or streams an S3 object after HeadObject size checks.
func OpenCSVReader(store ObjectStore, csvPath, bucket, s3Key string) (io.ReadCloser, error) {
	s3Key = strings.TrimSpace(s3Key)
	if s3Key != "" {
		bucket = strings.TrimSpace(bucket)
		if bucket == "" {
			bucket = FallbackS3Bucket()
		}
		if bucket == "" {
			return nil, fmt.Errorf("%s is required for s3Key", S3BucketEnvName)
		}
		if store == nil {
			return nil, fmt.Errorf("s3 client not initialized")
		}
		size, err := store.HeadObject(bucket, s3Key)
		if err != nil {
			return nil, err
		}
		maxBytes := MaxUploadBytes()
		if size > maxBytes {
			return nil, fmt.Errorf("s3 object size %d exceeds max size of %d bytes", size, maxBytes)
		}
		if size <= 0 {
			return nil, fmt.Errorf("s3 object is empty")
		}
		return store.GetObject(bucket, s3Key)
	}
	csvPath = strings.TrimSpace(csvPath)
	if csvPath == "" {
		return nil, fmt.Errorf("csv path or s3Key is required")
	}
	resolved, err := ResolveAllowedCSVPath(csvPath)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("open csv: %w", err)
	}
	return f, nil
}
