package handlers

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wecredit/communication-sdk/internal/csvfallback"
	"github.com/wecredit/communication-sdk/internal/middleware"
	internalredis "github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/sdk/queue"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// CsvWhatsappFallbackHandler exposes admin APIs for the Marketing-bypass WA CSV publisher.
type CsvWhatsappFallbackHandler struct{}

func NewCsvWhatsappFallbackHandler() *CsvWhatsappFallbackHandler {
	return &CsvWhatsappFallbackHandler{}
}

type csvFallbackAPIResponse struct {
	Success bool                 `json:"success"`
	Data    interface{}          `json:"data,omitempty"`
	Message string               `json:"message,omitempty"`
	Error   *csvFallbackAPIError `json:"error,omitempty"`
}

type csvFallbackAPIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeCsvFallbackSuccess(c *gin.Context, status int, data interface{}, message string) {
	c.JSON(status, csvFallbackAPIResponse{Success: true, Data: data, Message: message})
}

func writeCsvFallbackError(c *gin.Context, status int, code, message string) {
	c.JSON(status, csvFallbackAPIResponse{
		Success: false,
		Error:   &csvFallbackAPIError{Code: code, Message: message},
	})
}

func jobStateResponse(state csvfallback.JobState, jobName string) gin.H {
	if state.JobName != "" {
		jobName = state.JobName
	}
	return gin.H{
		"jobName":        csvfallback.SanitizeJobName(jobName),
		"filePath":       state.FilePath,
		"s3Key":          state.S3Key,
		"bucket":         state.Bucket,
		"lane":           state.Lane,
		"status":         state.Status,
		"runId":          state.RunID,
		"lastLineNo":     state.LastLineNo,
		"publishedCount": state.PublishedCount,
		"skippedCount":   state.SkippedCount,
		"updatedOn":      state.UpdatedOn,
		"pauseRequested": state.PauseRequested,
	}
}

// CreateUpload POST /csv-whatsapp-fallback/uploads  body: { jobName }
func (h *CsvWhatsappFallbackHandler) CreateUpload(c *gin.Context) {
	if err := middleware.EnforceClientAccess(c, variables.WeCredit); err != nil {
		writeCsvFallbackError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}
	var body struct {
		JobName string `json:"jobName"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", "jobName is required")
		return
	}
	if queue.S3Client == nil {
		writeCsvFallbackError(c, http.StatusServiceUnavailable, "S3_UNAVAILABLE", "s3 client not initialized")
		return
	}
	result, err := csvfallback.CreatePresignedUpload(csvfallback.S3ObjectStore{Client: queue.S3Client}, body.JobName, time.Now())
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "required"),
			strings.Contains(msg, "job name"),
			strings.Contains(msg, "must contain only"):
			writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", msg)
		default:
			writeCsvFallbackError(c, http.StatusInternalServerError, "PRESIGN_FAILED", msg)
		}
		return
	}
	writeCsvFallbackSuccess(c, http.StatusOK, gin.H{
		"jobName":   result.JobName,
		"bucket":    result.Bucket,
		"s3Key":     result.S3Key,
		"uploadUrl": result.UploadURL,
		"expiresAt": result.ExpiresAt.Format(time.RFC3339),
		"maxBytes":  result.MaxBytes,
	}, "presigned upload url created")
}

// writeJobLookupError answers a get/pause failure; a lane mismatch is a 409.
func writeJobLookupError(c *gin.Context, err error) {
	if errors.Is(err, csvfallback.ErrJobLaneMismatch) {
		writeCsvFallbackError(c, http.StatusConflict, "JOB_LANE_MISMATCH", err.Error())
		return
	}
	writeCsvFallbackError(c, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
}

func writeStartJobError(c *gin.Context, err error) {
	msg := err.Error()
	switch {
	case errors.Is(err, csvfallback.ErrJobLaneMismatch):
		writeCsvFallbackError(c, http.StatusConflict, "JOB_LANE_MISMATCH", msg)
	case strings.Contains(msg, "already running"):
		writeCsvFallbackError(c, http.StatusConflict, "JOB_RUNNING", msg)
	case strings.Contains(msg, "is DONE"):
		writeCsvFallbackError(c, http.StatusConflict, "JOB_DONE", msg)
	case strings.Contains(msg, "required"),
		strings.Contains(msg, "not readable"),
		strings.Contains(msg, "only client"),
		strings.Contains(msg, "must contain only"),
		strings.Contains(msg, "must be under upload dir"),
		strings.Contains(msg, "must start with"),
		strings.Contains(msg, "must be under"),
		strings.Contains(msg, "must end with"),
		strings.Contains(msg, "s3Key"),
		strings.Contains(msg, "job name"),
		strings.Contains(msg, "unsupported csv fallback lane"):
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", msg)
	default:
		writeCsvFallbackError(c, http.StatusInternalServerError, "INTERNAL_ERROR", msg)
	}
}

// StartJob POST /csv-whatsapp-fallback/jobs
// Multipart (preferred for admin_dashboard): file + jobName [+ dryRun, resume, batch]
// JSON (ops): { jobName, csvPath, dryRun?, resume?, batch? }
func (h *CsvWhatsappFallbackHandler) StartJob(c *gin.Context) {
	if err := middleware.EnforceClientAccess(c, variables.WeCredit); err != nil {
		writeCsvFallbackError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}

	ct := c.GetHeader("Content-Type")
	if strings.Contains(strings.ToLower(ct), "multipart/form-data") {
		h.startJobMultipart(c)
		return
	}

	var req csvfallback.StartRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", "request body is invalid")
		return
	}
	req.Lane = csvfallback.LaneWeCreditWhatsapp

	state, err := csvfallback.StartJob(c.Request.Context(), req)
	if err != nil {
		writeStartJobError(c, err)
		return
	}
	writeCsvFallbackSuccess(c, http.StatusAccepted, jobStateResponse(state, req.JobName), "csv whatsapp fallback job accepted")
}

func (h *CsvWhatsappFallbackHandler) startJobMultipart(c *gin.Context) {
	maxBytes := csvfallback.MaxUploadBytes()
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes+1024*1024) // allow multipart overhead

	jobName, err := csvfallback.ValidateJobName(c.PostForm("jobName"))
	if err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}

	file, _, err := c.Request.FormFile("file")
	if err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_CSV", "file is required")
		return
	}
	defer file.Close()

	// Size is enforced once in SaveUpload (LimitedReader); FormFile Size is often 0 for streamed bodies.
	path, written, err := csvfallback.SaveUpload(jobName, file, maxBytes)
	if err != nil {
		if strings.Contains(err.Error(), "exceeds max size") {
			writeCsvFallbackError(c, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", err.Error())
			return
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) || errors.Is(err, io.ErrUnexpectedEOF) {
			writeCsvFallbackError(c, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE",
				"upload exceeds max size of "+strconv.FormatInt(maxBytes, 10)+" bytes")
			return
		}
		writeCsvFallbackError(c, http.StatusInternalServerError, "UPLOAD_FAILED", err.Error())
		return
	}

	dryRun, err := parseFormBool(c.PostForm("dryRun"), false)
	if err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", "dryRun must be true or false")
		return
	}
	// New multipart upload defaults resume=false so a replacement CSV is not skipped by the old cursor.
	resume := false
	if raw := strings.TrimSpace(c.PostForm("resume")); raw != "" {
		v, parseErr := parseFormBool(raw, false)
		if parseErr != nil {
			writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", "resume must be true or false")
			return
		}
		resume = v
	}
	req := csvfallback.StartRequest{
		JobName:       jobName,
		CSVPath:       path,
		DryRun:        dryRun,
		Resume:        &resume,
		Batch:         parseFormInt(c.PostForm("batch"), 0),
		Lane:          csvfallback.LaneWeCreditWhatsapp,
		ReplaceUpload: true,
	}

	state, err := csvfallback.StartJob(c.Request.Context(), req)
	if err != nil {
		writeStartJobError(c, err)
		return
	}
	data := jobStateResponse(state, jobName)
	data["uploadedBytes"] = written
	writeCsvFallbackSuccess(c, http.StatusAccepted, data, "csv whatsapp fallback upload accepted")
}

func parseFormBool(raw string, defaultVal bool) (bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultVal, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid boolean %q", raw)
	}
	return v, nil
}

func parseFormInt(raw string, defaultVal int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return defaultVal
	}
	return v
}

// GetJob GET /csv-whatsapp-fallback/jobs?jobName=
func (h *CsvWhatsappFallbackHandler) GetJob(c *gin.Context) {
	if err := middleware.EnforceClientAccess(c, variables.WeCredit); err != nil {
		writeCsvFallbackError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}
	jobName, err := csvfallback.ValidateJobName(c.Query("jobName"))
	if err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	state, err := csvfallback.GetJob(c.Request.Context(), internalredis.RDB, jobName, csvfallback.LaneWeCreditWhatsapp)
	if err != nil {
		writeJobLookupError(c, err)
		return
	}
	writeCsvFallbackSuccess(c, http.StatusOK, jobStateResponse(state, jobName), "csv whatsapp fallback job status")
}

// PauseJob POST /csv-whatsapp-fallback/jobs/pause  body: { jobName }
func (h *CsvWhatsappFallbackHandler) PauseJob(c *gin.Context) {
	if err := middleware.EnforceClientAccess(c, variables.WeCredit); err != nil {
		writeCsvFallbackError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}
	var body struct {
		JobName string `json:"jobName"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", "jobName is required")
		return
	}
	jobName, err := csvfallback.ValidateJobName(body.JobName)
	if err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	state, err := csvfallback.PauseJob(c.Request.Context(), internalredis.RDB, jobName, csvfallback.LaneWeCreditWhatsapp)
	if err != nil {
		writeJobLookupError(c, err)
		return
	}
	writeCsvFallbackSuccess(c, http.StatusOK, jobStateResponse(state, jobName), "pause requested")
}

// ResumeJob POST /csv-whatsapp-fallback/jobs/resume  body: { jobName, csvPath?, dryRun?, batch? }
func (h *CsvWhatsappFallbackHandler) ResumeJob(c *gin.Context) {
	if err := middleware.EnforceClientAccess(c, variables.WeCredit); err != nil {
		writeCsvFallbackError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}
	var req csvfallback.StartRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", "request body is invalid")
		return
	}
	resume := true
	req.Resume = &resume
	req.Lane = csvfallback.LaneWeCreditWhatsapp
	state, err := csvfallback.StartJob(c.Request.Context(), req)
	if err != nil {
		writeStartJobError(c, err)
		return
	}
	writeCsvFallbackSuccess(c, http.StatusAccepted, jobStateResponse(state, req.JobName), "csv whatsapp fallback job resumed")
}
