package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/middleware"
	"github.com/wecredit/communication-sdk/internal/models/apiModels"
	services "github.com/wecredit/communication-sdk/internal/services/apiServices"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"gorm.io/gorm"
)

const (
	defaultTemplatePageSize = 25
	maxTemplatePageSize     = 100
	maxTemplateSearchLength = 100
)

var canonicalStagePattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,7})(\.[0-9]{1,2})?$`)

type TemplateHandler struct {
	Service *services.TemplateService
}

func NewTemplateHandler(s *services.TemplateService) *TemplateHandler {
	return &TemplateHandler{Service: s}
}

func (h *TemplateHandler) GetTemplates(c *gin.Context) {
	page, pageSize, err := parseTemplatePagination(c)
	if err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_PAGINATION", err.Error())
		return
	}

	stage := strings.TrimSpace(c.Query("stage"))
	if stage != "" && !canonicalStagePattern.MatchString(stage) {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_STAGE", "stage must be a non-negative decimal with at most two decimal places")
		return
	}

	search := strings.TrimSpace(c.Query("search"))
	if utf8.RuneCountInString(search) > maxTemplateSearchLength {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_SEARCH", fmt.Sprintf("search must be at most %d characters", maxTemplateSearchLength))
		return
	}

	client, err := middleware.ApplyClientListFilter(c, strings.TrimSpace(c.Query("client")))
	if err != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}

	scope, _ := middleware.GetCommAdminScope(c)
	sortBy, sortDir := parseListSortQuery(c)
	result, err := h.Service.GetTemplates(apiModels.TemplateListParams{
		Process:      strings.ToUpper(strings.TrimSpace(c.Query("process"))),
		Stage:        stage,
		Channel:      strings.ToUpper(strings.TrimSpace(c.Query("channel"))),
		Vendor:       strings.ToUpper(strings.TrimSpace(c.Query("vendor"))),
		Client:       client,
		Search:       search,
		SortBy:       sortBy,
		SortDir:      sortDir,
		Unrestricted: scope.Unrestricted,
		Page:         page,
		PageSize:     pageSize,
	})
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	writeTemplateSuccess(c, http.StatusOK, result.Items, "Templates retrieved successfully", templatePaginationMeta(page, pageSize, result.TotalItems))
}

func templatePaginationMeta(page, pageSize int, totalItems int64) *apiModels.TemplatePaginationMeta {
	totalPages := calculateTotalPages(totalItems, pageSize)
	return &apiModels.TemplatePaginationMeta{
		Page:            page,
		PageSize:        pageSize,
		TotalItems:      totalItems,
		TotalPages:      totalPages,
		HasNextPage:     int64(page) < totalPages,
		HasPreviousPage: page > 1 && totalItems > 0,
	}
}

func (h *TemplateHandler) ListTemplateProcesses(c *gin.Context) {
	client, err := middleware.ApplyClientListFilter(c, strings.TrimSpace(c.Query("client")))
	if err != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}

	processes, err := h.Service.ListDistinctProcesses(client)
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	writeTemplateSuccess(c, http.StatusOK, processes, "Processes retrieved successfully", nil)
}

func (h *TemplateHandler) GetTemplateByID(c *gin.Context) {
	id, err := parseTemplateID(c.Param("id"))
	if err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_TEMPLATE_ID", err.Error())
		return
	}

	template, err := h.Service.GetTemplateByID(uint(id))
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	if err := middleware.EnforceClientAccess(c, template.Client); err != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}

	writeTemplateSuccess(c, http.StatusOK, apiModels.NewTemplateDetailsResponse(template), "Template details retrieved successfully", nil)
}

func (h *TemplateHandler) AddTemplate(c *gin.Context) {
	var request apiModels.TemplateCreateRequest
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", fmt.Sprintf("request body is invalid: %v", err))
		return
	}

	if err := ensureJSONBodyEnded(decoder); err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", err.Error())
		return
	}

	template := request.Template()
	if err := middleware.EnforceClientAccess(c, template.Client); err != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}

	if err := h.Service.AddTemplate(&template, middleware.CommAdminUsername(c)); err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	writeTemplateSuccess(c, http.StatusCreated, gin.H{"id": template.Id}, "Template created successfully", nil)
}

// BulkImportTemplates imports create-only template rows from a multipart CSV.
func (h *TemplateHandler) BulkImportTemplates(c *gin.Context) {
	dryRun := false
	if raw := strings.TrimSpace(c.PostForm("dryRun")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST", "dryRun must be true or false")
			return
		}
		dryRun = parsed
	}
	file, _, err := c.Request.FormFile("file")
	if err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_CSV", "file is required")
		return
	}
	defer file.Close()
	maxRows, maxBytes := services.BulkTemplateImportLimits()
	rows, err := services.ParseBulkTemplateCSV(file, maxRows, maxBytes)
	if err != nil {
		writeBulkImportParseError(c, err)
		return
	}

	for _, row := range rows {
		if err := middleware.EnforceClientAccess(c, row.Template.Client); err != nil {
			writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
			return
		}
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		writeTemplateError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "unable to read import file")
		return
	}

	// Do not bind the database transaction to the browser/Postman connection.
	// A client disconnect must not interrupt an already-started all-or-nothing
	// import. The Gateway uses the same timeout, so normal requests still get a
	// completed response instead of a 504 while the transaction is running.
	timeoutSeconds, timeoutErr := strconv.Atoi(strings.TrimSpace(config.Configs.TemplateBulkImportTimeoutSeconds))
	if timeoutErr != nil || timeoutSeconds <= 0 {
		// Leave time for the gateway to receive the rollback/result before its
		// fixed 50-second request deadline.
		timeoutSeconds = 45
	}
	if timeoutSeconds > 45 {
		timeoutSeconds = 45
	}
	operationCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), time.Duration(timeoutSeconds)*time.Second)
	defer cancel()
	result, err := h.Service.BulkImportTemplates(operationCtx, file, dryRun, middleware.CommAdminUsername(c))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			writeTemplateError(c, http.StatusGatewayTimeout, "TEMPLATE_IMPORT_TIMEOUT", "template import timed out and was rolled back")
			return
		}
		if strings.Contains(err.Error(), "header") || strings.Contains(err.Error(), "headers") {
			writeTemplateError(c, http.StatusBadRequest, "INVALID_HEADERS", err.Error())
			return
		}
		if strings.Contains(err.Error(), "no valid rows") {
			writeTemplateError(c, http.StatusBadRequest, "TEMPLATE_VALIDATION_FAILED", err.Error())
			return
		}
		if strings.Contains(err.Error(), "exceeds") || strings.Contains(err.Error(), "limit") {
			writeTemplateError(c, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", err.Error())
			return
		}
		if strings.Contains(err.Error(), "busy") || strings.Contains(err.Error(), "1205") || strings.Contains(err.Error(), "1213") {
			writeTemplateError(c, http.StatusServiceUnavailable, "TEMPLATE_IMPORT_BUSY", "template import is busy; retry the request")
			return
		}
		if strings.Contains(err.Error(), "CSV") || strings.Contains(err.Error(), "decimal") || strings.Contains(err.Error(), "integer") {
			writeTemplateError(c, http.StatusBadRequest, "INVALID_CSV", err.Error())
			return
		}
		writeTemplateError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "an internal error occurred")
		return
	}
	status := http.StatusOK
	if !dryRun && result.FailedRows == 0 && result.InsertedRows+result.ReactivatedRows == result.TotalRows {
		status = http.StatusCreated
	}
	writeTemplateSuccess(c, status, result, fmt.Sprintf("%d of %d rows imported, %d reactivated, %d failed", result.InsertedRows, result.TotalRows, result.ReactivatedRows, result.FailedRows), nil)
}

func writeBulkImportParseError(c *gin.Context, err error) {
	if strings.Contains(err.Error(), "header") || strings.Contains(err.Error(), "headers") {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_HEADERS", err.Error())
		return
	}

	if strings.Contains(err.Error(), "exceeds") || strings.Contains(err.Error(), "limit") {
		writeTemplateError(c, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", err.Error())
		return
	}

	writeTemplateError(c, http.StatusBadRequest, "INVALID_CSV", err.Error())
}

func (h *TemplateHandler) UpdateTemplateById(c *gin.Context) {
	id, err := parseTemplateID(c.Param("id"))
	if err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_TEMPLATE_ID", err.Error())
		return
	}

	var updates apiModels.TemplateUpdateRequest
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&updates); err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", fmt.Sprintf("request body is invalid: %v", err))
		return
	}

	if err := ensureJSONBodyEnded(decoder); err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", err.Error())
		return
	}

	existing, err := h.Service.GetTemplateByID(uint(id))
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	if err := middleware.EnforceClientAccess(c, existing.Client); err != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}

	if updates.Client != nil {
		if err := middleware.EnforceClientAccess(c, *updates.Client); err != nil {
			writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
			return
		}
	}

	template, err := h.Service.UpdateTemplateById(id, updates, middleware.CommAdminUsername(c))
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	writeTemplateSuccess(c, http.StatusOK, apiModels.NewTemplateDetailsResponse(template), "Template updated successfully", nil)
}

func (h *TemplateHandler) DeleteTemplate(c *gin.Context) {
	if middleware.CommAdminRole(c) != "marketing" {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "template deletion is restricted to the Marketing role")
		return
	}

	id, err := parseTemplateID(c.Param("id"))
	if err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_TEMPLATE_ID", err.Error())
		return
	}

	existing, err := h.Service.GetTemplateByID(uint(id))
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	if err := middleware.EnforceClientAccess(c, existing.Client); err != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}

	if err := h.Service.DeleteTemplate(id); err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	writeTemplateSuccess(c, http.StatusOK, gin.H{"id": id}, "Template deleted successfully", nil)
}

func (h *TemplateHandler) SetTemplatesActive(c *gin.Context) {
	var request apiModels.TemplateBulkStatusRequest
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", fmt.Sprintf("request body is invalid: %v", err))
		return
	}

	if err := ensureJSONBodyEnded(decoder); err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST_BODY", err.Error())
		return
	}

	if len(request.IDs) == 0 || len(request.IDs) > maxTemplatePageSize || request.IsActive == nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST", "ids must contain 1 to 100 template IDs and isActive is required")
		return
	}

	seen := make(map[int]struct{}, len(request.IDs))
	for _, id := range request.IDs {
		if id <= 0 {
			writeTemplateError(c, http.StatusBadRequest, "INVALID_TEMPLATE_ID", "template IDs must be positive integers")
			return
		}

		if _, exists := seen[id]; exists {
			writeTemplateError(c, http.StatusBadRequest, "INVALID_REQUEST", "template IDs must be unique")
			return
		}
		seen[id] = struct{}{}
	}

	scope, ok := middleware.GetCommAdminScope(c)
	if !ok {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return
	}

	if err := h.Service.SetTemplatesActive(request.IDs, *request.IsActive, middleware.CommAdminUsername(c), scope.AllowedClients, scope.Unrestricted); err != nil {
		writeTemplateServiceError(c, err)
		return
	}

	writeTemplateSuccess(c, http.StatusOK, gin.H{"ids": request.IDs, "isActive": *request.IsActive}, "Template statuses updated successfully", nil)
}

func parseTemplatePagination(c *gin.Context) (int, int, error) {
	page, err := parsePositiveQueryInt(c.Query("page"), 1)
	if err != nil {
		return 0, 0, fmt.Errorf("page must be a positive integer")
	}

	pageSize, err := parsePositiveQueryInt(c.Query("pageSize"), defaultTemplatePageSize)
	if err != nil || pageSize > maxTemplatePageSize {
		return 0, 0, fmt.Errorf("pageSize must be between 1 and %d", maxTemplatePageSize)
	}

	if page > int(^uint(0)>>1)/pageSize {
		return 0, 0, errors.New("page is too large")
	}

	return page, pageSize, nil
}

// parseListSortQuery reads sortBy/sort_by and sortDir/sort_order/sortOrder (camelCase preferred).
func parseListSortQuery(c *gin.Context) (sortBy, sortDir string) {
	sortBy = strings.TrimSpace(c.Query("sortBy"))
	if sortBy == "" {
		sortBy = strings.TrimSpace(c.Query("sort_by"))
	}

	sortDir = strings.TrimSpace(c.Query("sortDir"))
	if sortDir == "" {
		sortDir = strings.TrimSpace(c.Query("sort_order"))
	}

	if sortDir == "" {
		sortDir = strings.TrimSpace(c.Query("sortOrder"))
	}

	return sortBy, sortDir
}

func parsePositiveQueryInt(raw string, defaultValue int) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultValue, nil
	}

	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, errors.New("value must be a positive integer")
	}

	return value, nil
}

func parseTemplateID(raw string) (int, error) {
	id, err := strconv.Atoi(raw)
	if err != nil || id <= 0 {
		return 0, errors.New("template ID must be a positive integer")
	}
	return id, nil
}

func calculateTotalPages(totalItems int64, pageSize int) int64 {
	if totalItems == 0 {
		return 0
	}
	return (totalItems + int64(pageSize) - 1) / int64(pageSize)
}

func ensureJSONBodyEnded(decoder *json.Decoder) error {
	var extra interface{}
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain exactly one JSON object")
		}

		return fmt.Errorf("request body is invalid: %w", err)
	}
	return nil
}

func writeTemplateSuccess(c *gin.Context, status int, data interface{}, message string, meta *apiModels.TemplatePaginationMeta) {
	c.JSON(status, apiModels.TemplateAPIResponse{
		Success: true,
		Data:    data,
		Message: message,
		Meta:    meta,
	})
}

func writeTemplateError(c *gin.Context, status int, code, message string) {
	c.JSON(status, apiModels.TemplateAPIResponse{
		Success: false,
		Error: &apiModels.TemplateAPIError{
			Code:    code,
			Message: message,
		},
	})
}

// writeTemplateServiceError writes an error to the response based on the Error Type.
func writeTemplateServiceError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, services.ErrTemplateNotFound), errors.Is(err, gorm.ErrRecordNotFound):
		writeTemplateError(c, http.StatusNotFound, "TEMPLATE_NOT_FOUND", "template was not found")

	case errors.Is(err, services.ErrTemplateConflict):
		writeTemplateError(c, http.StatusConflict, "TEMPLATE_CONFLICT", err.Error())

	case errors.Is(err, services.ErrTemplateDuplicate):
		writeTemplateError(c, http.StatusConflict, "TEMPLATE_DUPLICATE", err.Error())

	case errors.Is(err, services.ErrTemplateValidation):
		message := strings.TrimPrefix(err.Error(), services.ErrTemplateValidation.Error()+": ")
		writeTemplateError(c, http.StatusBadRequest, "TEMPLATE_VALIDATION_FAILED", message)

	case errors.Is(err, services.ErrInvalidSort):
		writeTemplateError(c, http.StatusBadRequest, "INVALID_SORT", err.Error())

	case errors.Is(err, services.ErrTemplateBusy), errors.Is(err, services.ErrConfigurationBusy):
		writeTemplateError(c, http.StatusServiceUnavailable, "TEMPLATE_BUSY", "template configuration is busy; retry the request")

	case errors.Is(err, services.ErrTemplateStale):
		writeTemplateError(c, http.StatusConflict, "TEMPLATE_STALE", "template changed while the request was being processed; retry the request")

	default:
		utils.Error(fmt.Errorf("template API request failed: %w", err))
		writeTemplateError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "an internal error occurred")
	}
}

func (h *TemplateHandler) GetWhatsappTemplateHealthSummary(c *gin.Context) {
	client, process, ok := h.whatsappTemplateHealthFilters(c)
	if !ok {
		return
	}
	page, pageSize, err := parseTemplatePagination(c)
	if err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_PAGINATION", err.Error())
		return
	}
	rows, err := h.Service.GetWhatsappTemplateHealthSummary(client, process, strings.TrimSpace(c.Query("vendor")))
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].ActiveTemplates < rows[j].ActiveTemplates
	})
	start := min((page-1)*pageSize, len(rows))
	end := min(page*pageSize, len(rows))
	writeTemplateSuccess(c, http.StatusOK, gin.H{"processes": rows[start:end]}, "WhatsApp template health summary retrieved successfully", templatePaginationMeta(page, pageSize, int64(len(rows))))
}

func (h *TemplateHandler) ListWhatsappTemplateHealthTemplates(c *gin.Context) {
	client, process, ok := h.whatsappTemplateHealthFilters(c)
	if !ok {
		return
	}
	page, pageSize, err := parseTemplatePagination(c)
	if err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_PAGINATION", err.Error())
		return
	}
	search := strings.TrimSpace(c.Query("search"))
	if utf8.RuneCountInString(search) > maxTemplateSearchLength {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_SEARCH", "search must be at most 100 characters")
		return
	}
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	if status != "" && status != "active" && status != "inactive" {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_STATUS", "status must be active or inactive")
		return
	}
	result, err := h.Service.ListWhatsappTemplateHealthTemplates(client, process, search, status, strings.TrimSpace(c.Query("vendor")), page, pageSize, false)
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}
	writeTemplateSuccess(c, http.StatusOK, result.Items, "WhatsApp templates retrieved successfully", templatePaginationMeta(page, pageSize, result.TotalItems))
}

func (h *TemplateHandler) ListWhatsappTemplateHealthChanges(c *gin.Context) {
	client, process, ok := h.whatsappTemplateHealthFilters(c)
	if !ok {
		return
	}
	page, pageSize, err := parseTemplatePagination(c)
	if err != nil {
		writeTemplateError(c, http.StatusBadRequest, "INVALID_PAGINATION", err.Error())
		return
	}
	result, err := h.Service.ListWhatsappTemplateHealthTemplates(client, process, "", "", strings.TrimSpace(c.Query("vendor")), page, pageSize, true)
	if err != nil {
		writeTemplateServiceError(c, err)
		return
	}
	writeTemplateSuccess(c, http.StatusOK, gin.H{"items": result.Items}, "WhatsApp templates deactivated by category sync retrieved successfully", templatePaginationMeta(page, pageSize, result.TotalItems))
}

func (h *TemplateHandler) whatsappTemplateHealthFilters(c *gin.Context) (string, string, bool) {
	if !strings.EqualFold(strings.TrimSpace(config.Configs.WhatsappTemplateHealthEnabled), "true") {
		writeTemplateError(c, http.StatusServiceUnavailable, "FEATURE_DISABLED", "WhatsApp template health is not enabled")
		return "", "", false
	}
	client, err := middleware.ApplyClientListFilter(c, strings.TrimSpace(c.Query("client")))
	if err != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client")
		return "", "", false
	}
	if client == "" {
		client = "wecredit"
	}
	if client != "wecredit" {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "WhatsApp template health is currently available for WeCredit only")
		return "", "", false
	}
	process, err := middleware.ApplyTemplateProcessFilter(c, c.Query("process"))
	if err != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this process")
		return "", "", false
	}
	if scope, ok := middleware.GetCommAdminScope(c); ok && scope.ProcessOwner {
		client = scope.AllowedClients[0]
	}
	if process != "" && middleware.EnforceTemplateHealthAccess(c, client, process) != nil {
		writeTemplateError(c, http.StatusForbidden, "FORBIDDEN", "access denied for this client or process")
		return "", "", false
	}
	return client, process, true
}
