package handlers_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/handlers"
	"github.com/wecredit/communication-sdk/internal/middleware"
	"github.com/wecredit/communication-sdk/internal/models/apiModels"
	services "github.com/wecredit/communication-sdk/internal/services/apiServices"
)

func TestGetTemplatesRejectsInvalidPagination(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name  string
		query string
	}{
		{name: "zero page", query: "?page=0"},
		{name: "page size above maximum", query: "?pageSize=101"},
		{name: "non numeric page size", query: "?pageSize=all"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			context, recorder := newTemplateContext("/templates/" + tt.query)
			handler := handlers.NewTemplateHandler(nil)

			handler.GetTemplates(context)

			assertTemplateError(t, recorder, http.StatusBadRequest, "INVALID_PAGINATION")
		})
	}
}

func TestWhatsappTemplateHealthRejectsInvalidPagination(t *testing.T) {
	previous := config.Configs.WhatsappTemplateHealthEnabled
	config.Configs.WhatsappTemplateHealthEnabled = "true"
	t.Cleanup(func() { config.Configs.WhatsappTemplateHealthEnabled = previous })

	handler := handlers.NewTemplateHandler(nil)
	endpoints := []struct {
		path   string
		handle gin.HandlerFunc
	}{
		{"/templates/health/summary", handler.GetWhatsappTemplateHealthSummary},
		{"/templates/health/templates", handler.ListWhatsappTemplateHealthTemplates},
		{"/templates/health/changes", handler.ListWhatsappTemplateHealthChanges},
	}
	for _, endpoint := range endpoints {
		t.Run(endpoint.path, func(t *testing.T) {
			for _, query := range []string{"?page=0", "?pageSize=101"} {
				context, recorder := newTemplateContext(endpoint.path + query)
				endpoint.handle(context)
				assertTemplateError(t, recorder, http.StatusBadRequest, "INVALID_PAGINATION")
			}
		})
	}
}

func TestGetTemplatesRejectsInvalidStage(t *testing.T) {
	context, recorder := newTemplateContext("/templates/?stage=1.234")
	handler := handlers.NewTemplateHandler(nil)

	handler.GetTemplates(context)

	assertTemplateError(t, recorder, http.StatusBadRequest, "INVALID_STAGE")
}

func TestGetTemplatesRejectsSearchTooLong(t *testing.T) {
	longSearch := strings.Repeat("a", 101)
	context, recorder := newTemplateContext("/templates/?search=" + longSearch)
	handler := handlers.NewTemplateHandler(nil)

	handler.GetTemplates(context)

	assertTemplateError(t, recorder, http.StatusBadRequest, "INVALID_SEARCH")
}

func TestGetTemplatesRejectsSearchTooLongByRunes(t *testing.T) {
	// 101 runes that are multi-byte in UTF-8; byte length would exceed 100 differently.
	longSearch := strings.Repeat("你", 101)
	context, recorder := newTemplateContext("/templates/?search=" + longSearch)
	handler := handlers.NewTemplateHandler(nil)

	handler.GetTemplates(context)

	assertTemplateError(t, recorder, http.StatusBadRequest, "INVALID_SEARCH")
}

func TestGetTemplatesRejectsInvalidSortBy(t *testing.T) {
	// Service validates sort; need a non-nil service with no DB call path — invalid sort fails before DB.
	context, recorder := newTemplateContext("/templates/?sortBy=not_a_column")
	handler := handlers.NewTemplateHandler(services.NewTemplateService(nil, nil))

	handler.GetTemplates(context)

	assertTemplateError(t, recorder, http.StatusBadRequest, "INVALID_SORT")
}

func TestListTemplateProcessesForbiddenForWrongClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/templates/processes?client=zapcash", nil)
	middleware.SetCommAdminScope(context, middleware.CommAdminScope{AllowedClients: []string{"wecredit"}})

	handler := handlers.NewTemplateHandler(nil)
	handler.ListTemplateProcesses(context)

	assertTemplateError(t, recorder, http.StatusForbidden, "FORBIDDEN")
}

func TestGetTemplateByIDRejectsInvalidID(t *testing.T) {
	context, recorder := newTemplateContext("/templates/id/not-a-number")
	context.Params = gin.Params{{Key: "id", Value: "not-a-number"}}
	handler := handlers.NewTemplateHandler(nil)

	handler.GetTemplateByID(context)

	assertTemplateError(t, recorder, http.StatusBadRequest, "INVALID_TEMPLATE_ID")
}

func TestDeleteTemplateRequiresExactMarketingRole(t *testing.T) {
	for _, role := range []string{"", "marketing_wecredit", "marketing_zapcash", "zapcash.marketing", "wecredit.marketing"} {
		t.Run(role, func(t *testing.T) {
			context, recorder := newTemplateContext("/templates/id/1")
			context.Params = gin.Params{{Key: "id", Value: "1"}}
			middleware.SetCommAdminRole(context, role)
			handlers.NewTemplateHandler(nil).DeleteTemplate(context)
			assertTemplateError(t, recorder, http.StatusForbidden, "FORBIDDEN")
		})
	}
}

func TestSetTemplatesActiveRejectsDuplicateIDs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPut, "/templates/active-state", strings.NewReader(`{"ids":[1,1],"isActive":false}`))
	middleware.SetCommAdminScope(context, middleware.CommAdminScope{Unrestricted: true})
	handlers.NewTemplateHandler(nil).SetTemplatesActive(context)
	assertTemplateError(t, recorder, http.StatusBadRequest, "INVALID_REQUEST")
}

func TestAddTemplateRejectsNonAllowlistedFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		body string
	}{
		{name: "database ID", body: `{"id":123}`},
		{name: "created timestamp", body: `{"createdOn":"2026-08-25T00:00:00Z"}`},
		{name: "updated timestamp", body: `{"updatedOn":"2026-08-25T00:00:00Z"}`},
		{name: "created by", body: `{"createdBy":"someone@wecredit.co.in"}`},
		{name: "updated by", body: `{"updatedBy":"someone@wecredit.co.in"}`},
		{name: "unknown field", body: `{"unexpected":"value"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(recorder)
			context.Request = httptest.NewRequest(http.MethodPost, "/templates/add-template", strings.NewReader(tt.body))
			context.Request.Header.Set("Content-Type", "application/json")

			handler := handlers.NewTemplateHandler(nil)
			handler.AddTemplate(context)

			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; body = %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), "unknown field") {
				t.Fatalf("response does not identify the rejected field: %s", recorder.Body.String())
			}
		})
	}
}

func TestAddTemplateRejectsMultipleJSONValues(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(
		http.MethodPost,
		"/templates/add-template",
		strings.NewReader(`{"client":"wecredit"} {"client":"other"}`),
	)
	context.Request.Header.Set("Content-Type", "application/json")

	handler := handlers.NewTemplateHandler(nil)
	handler.AddTemplate(context)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body = %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
	}
}

func TestBulkImportTemplatesRejectsRowsOutsideAdminScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	file, err := writer.CreateFormFile("file", "templates.csv")
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.Write([]byte("Client,Channel,Process,Vendor\nzapcash,SMS,MARKETING,PINNACLE\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "/templates/bulk-import", &body)
	context.Request.Header.Set("Content-Type", writer.FormDataContentType())
	middleware.SetCommAdminScope(context, middleware.CommAdminScope{AllowedClients: []string{"wecredit"}})

	handler := handlers.NewTemplateHandler(nil)
	handler.BulkImportTemplates(context)

	assertTemplateError(t, recorder, http.StatusForbidden, "FORBIDDEN")
}

func newTemplateContext(target string) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, target, nil)
	middleware.SetCommAdminScope(context, middleware.CommAdminScope{Unrestricted: true})
	return context, recorder
}

func assertTemplateError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, status, recorder.Body.String())
	}
	var response apiModels.TemplateAPIResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Success {
		t.Fatal("success = true, want false")
	}
	if response.Error == nil || response.Error.Code != code {
		t.Fatalf("error = %#v, want code %q", response.Error, code)
	}
}
