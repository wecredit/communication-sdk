package handlers

import (
	"errors"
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
)

// CsvFallbackHandler exposes lane-aware admin APIs for CSV Marketing-bypass publish.
type CsvFallbackHandler struct{}

func NewCsvFallbackHandler() *CsvFallbackHandler {
	return &CsvFallbackHandler{}
}

func resolveLaneParam(c *gin.Context) (csvfallback.Lane, bool) {
	lane, err := csvfallback.ResolveLane(c.Param("lane"))
	if err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_LANE", err.Error())
		return csvfallback.Lane{}, false
	}
	return lane, true
}

func enforceLaneClient(c *gin.Context, lane csvfallback.Lane) bool {
	if err := middleware.EnforceClientAccess(c, lane.Client); err != nil {
		writeCsvFallbackError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return false
	}
	return true
}

// CreateUpload POST /csv-fallback/:lane/uploads
func (h *CsvFallbackHandler) CreateUpload(c *gin.Context) {
	lane, ok := resolveLaneParam(c)
	if !ok {
		return
	}
	if !enforceLaneClient(c, lane) {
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
	result, err := csvfallback.CreatePresignedUploadForLane(csvfallback.S3ObjectStore{Client: queue.S3Client}, lane.ID, body.JobName, time.Now())
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "required"),
			strings.Contains(msg, "job name"),
			strings.Contains(msg, "must contain only"),
			strings.Contains(msg, "unsupported csv fallback lane"):
			writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", msg)
		default:
			writeCsvFallbackError(c, http.StatusInternalServerError, "PRESIGN_FAILED", msg)
		}
		return
	}
	writeCsvFallbackSuccess(c, http.StatusOK, gin.H{
		"lane":      lane.ID,
		"jobName":   result.JobName,
		"bucket":    result.Bucket,
		"s3Key":     result.S3Key,
		"uploadUrl": result.UploadURL,
		"expiresAt": result.ExpiresAt.Format(time.RFC3339),
		"maxBytes":  result.MaxBytes,
	}, "presigned upload url created")
}

// StartJob POST /csv-fallback/:lane/jobs
func (h *CsvFallbackHandler) StartJob(c *gin.Context) {
	lane, ok := resolveLaneParam(c)
	if !ok {
		return
	}
	if !enforceLaneClient(c, lane) {
		return
	}

	ct := c.GetHeader("Content-Type")
	if strings.Contains(strings.ToLower(ct), "multipart/form-data") {
		h.startJobMultipart(c, lane)
		return
	}

	var req csvfallback.StartRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", "request body is invalid")
		return
	}
	req.Lane = lane.ID
	state, err := csvfallback.StartJob(c.Request.Context(), req)
	if err != nil {
		writeStartJobError(c, err)
		return
	}
	data := jobStateResponse(state, req.JobName)
	data["lane"] = lane.ID
	writeCsvFallbackSuccess(c, http.StatusAccepted, data, "csv fallback job accepted")
}

func (h *CsvFallbackHandler) startJobMultipart(c *gin.Context, lane csvfallback.Lane) {
	maxBytes := csvfallback.MaxUploadBytes()
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes+1024*1024)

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
		Lane:          lane.ID,
		ReplaceUpload: true,
	}

	state, err := csvfallback.StartJob(c.Request.Context(), req)
	if err != nil {
		writeStartJobError(c, err)
		return
	}
	data := jobStateResponse(state, jobName)
	data["uploadedBytes"] = written
	data["lane"] = lane.ID
	writeCsvFallbackSuccess(c, http.StatusAccepted, data, "csv fallback upload accepted")
}

// GetJob GET /csv-fallback/:lane/jobs?jobName=
func (h *CsvFallbackHandler) GetJob(c *gin.Context) {
	lane, ok := resolveLaneParam(c)
	if !ok {
		return
	}
	if !enforceLaneClient(c, lane) {
		return
	}
	jobName, err := csvfallback.ValidateJobName(c.Query("jobName"))
	if err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	state, err := csvfallback.GetJob(c.Request.Context(), internalredis.RDB, jobName, lane.ID)
	if err != nil {
		writeJobLookupError(c, err)
		return
	}
	data := jobStateResponse(state, jobName)
	if state.Lane == "" {
		data["lane"] = lane.ID
	}
	writeCsvFallbackSuccess(c, http.StatusOK, data, "csv fallback job status")
}

// PauseJob POST /csv-fallback/:lane/jobs/pause
func (h *CsvFallbackHandler) PauseJob(c *gin.Context) {
	lane, ok := resolveLaneParam(c)
	if !ok {
		return
	}
	if !enforceLaneClient(c, lane) {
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
	state, err := csvfallback.PauseJob(c.Request.Context(), internalredis.RDB, jobName, lane.ID)
	if err != nil {
		writeJobLookupError(c, err)
		return
	}
	data := jobStateResponse(state, jobName)
	data["lane"] = lane.ID
	writeCsvFallbackSuccess(c, http.StatusOK, data, "pause requested")
}

// ResumeJob POST /csv-fallback/:lane/jobs/resume
func (h *CsvFallbackHandler) ResumeJob(c *gin.Context) {
	lane, ok := resolveLaneParam(c)
	if !ok {
		return
	}
	if !enforceLaneClient(c, lane) {
		return
	}
	var req csvfallback.StartRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeCsvFallbackError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", "request body is invalid")
		return
	}
	resume := true
	req.Resume = &resume
	req.Lane = lane.ID
	state, err := csvfallback.StartJob(c.Request.Context(), req)
	if err != nil {
		writeStartJobError(c, err)
		return
	}
	data := jobStateResponse(state, req.JobName)
	data["lane"] = lane.ID
	writeCsvFallbackSuccess(c, http.StatusAccepted, data, "csv fallback job resumed")
}

// ListLanes GET /csv-fallback/lanes
func (h *CsvFallbackHandler) ListLanes(c *gin.Context) {
	lanes := csvfallback.AllLanes()
	out := make([]gin.H, 0, len(lanes))
	for _, lane := range lanes {
		if middleware.EnforceClientAccess(c, lane.Client) != nil {
			continue
		}
		out = append(out, gin.H{
			"id":           lane.ID,
			"enabled":      lane.QueueURL() != "",
			"client":       lane.Client,
			"channel":      lane.Channel,
			"schema":       lane.Schema,
			"cutoffHour":   lane.CutoffHour,
			"asyncChannel": lane.AsyncChannel,
		})
	}
	writeCsvFallbackSuccess(c, http.StatusOK, gin.H{"lanes": out}, "csv fallback lanes")
}
