package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wecredit/communication-sdk/internal/middleware"
)

func TestResolveCommAdminScope(t *testing.T) {
	cfg := middleware.NewCommScopeConfig("marketing", "marketing_")

	tests := []struct {
		name         string
		role         string
		username     string
		unrestricted bool
		processOwner bool
		allowed      string
		wantErr      bool
	}{
		{
			name:         "marketing is unrestricted",
			role:         "marketing",
			username:     "marketing@wecredit.co.in",
			unrestricted: true,
		},
		{
			name:     "marketing_wecredit is scoped",
			role:     "marketing_wecredit",
			username: "wecredit@wecredit.co.in",
			allowed:  "wecredit",
		},
		{
			name:     "marketing_zapcash is scoped",
			role:     "marketing_zapcash",
			username: "zapcash@wecredit.co.in",
			allowed:  "zapcash",
		},
		{
			name:    "marketing_wecredit does not inherit marketing access",
			role:    "marketing_wecredit",
			wantErr: false,
		},
		{
			name:    "unknown role is rejected",
			role:    "sales",
			wantErr: true,
		},
		{
			name:    "retired WeCredit process owner role is rejected",
			role:    "process_owner:wecredit",
			wantErr: true,
		},
		{
			name:         "username fallback for marketing",
			username:     "marketing@wecredit.co.in",
			unrestricted: true,
		},
		{
			name:     "username fallback for marketing_wecredit",
			username: "marketing_wecredit@wecredit.co.in",
			allowed:  "wecredit",
		},
		{
			name:         "username fallback for read-only WeCredit process owner",
			username:     "marketing_wecredit_process@wecredit.co.in",
			allowed:      "wecredit",
			processOwner: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scope, err := middleware.ResolveCommAdminScope(tt.role, tt.username, cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if scope.Unrestricted != tt.unrestricted {
				t.Fatalf("unrestricted = %v, want %v", scope.Unrestricted, tt.unrestricted)
			}
			if scope.ProcessOwner != tt.processOwner {
				t.Fatalf("process owner = %v, want %v", scope.ProcessOwner, tt.processOwner)
			}
			if tt.allowed != "" {
				if len(scope.AllowedClients) != 1 || scope.AllowedClients[0] != tt.allowed {
					t.Fatalf("allowed clients = %#v, want [%q]", scope.AllowedClients, tt.allowed)
				}
			}
		})
	}
}

func TestApplyClientListFilter(t *testing.T) {
	cfg := middleware.NewCommScopeConfig("marketing", "marketing_")
	scope, err := middleware.ResolveCommAdminScope("marketing_wecredit", "wecredit@wecredit.co.in", cfg)
	if err != nil {
		t.Fatalf("resolve scope: %v", err)
	}

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	middleware.SetCommAdminScope(context, scope)

	client, err := middleware.ApplyClientListFilter(context, "")
	if err != nil {
		t.Fatalf("apply filter: %v", err)
	}
	if client != "wecredit" {
		t.Fatalf("client = %q, want wecredit", client)
	}

	if _, err := middleware.ApplyClientListFilter(context, "zapcash"); err == nil {
		t.Fatal("expected forbidden for mismatched client query")
	}
}

func TestWeCreditProcessOwnerCanReadAllWeCreditProcesses(t *testing.T) {
	scope, err := middleware.ResolveCommAdminScope("marketing_wecredit_process", "", middleware.NewCommScopeConfig("", ""))
	if err != nil || !scope.ProcessOwner || scope.Unrestricted {
		t.Fatalf("expected restricted process-owner scope, got %+v, %v", scope, err)
	}
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	middleware.SetCommAdminScope(context, scope)
	if client, err := middleware.ApplyClientListFilter(context, ""); err != nil || client != "wecredit" {
		t.Fatalf("expected WeCredit client, got %q, %v", client, err)
	}
	for _, process := range []string{"", "BRANCH", "TRUSTPAISA"} {
		if filtered, err := middleware.ApplyTemplateProcessFilter(context, process); err != nil || filtered != process {
			t.Errorf("process %q resolved to %q, %v", process, filtered, err)
		}
	}
	if err := middleware.EnforceTemplateHealthAccess(context, "zapcash", "BRANCH"); err == nil {
		t.Fatal("expected ZapCash access to be denied")
	}
	middleware.EnforceProcessOwnerReadOnly(context)
	if recorder.Code != http.StatusForbidden || !context.IsAborted() {
		t.Fatalf("expected regular admin operations to be blocked, got %d", recorder.Code)
	}
}

func TestEnforceClientAccess(t *testing.T) {
	cfg := middleware.NewCommScopeConfig("marketing", "marketing_")
	scope, err := middleware.ResolveCommAdminScope("marketing_zapcash", "zapcash@wecredit.co.in", cfg)
	if err != nil {
		t.Fatalf("resolve scope: %v", err)
	}

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	middleware.SetCommAdminScope(context, scope)

	if err := middleware.EnforceClientAccess(context, "zapcash"); err != nil {
		t.Fatalf("expected zapcash access: %v", err)
	}
	if err := middleware.EnforceClientAccess(context, "wecredit"); err == nil {
		t.Fatal("expected forbidden for wecredit")
	}
}

func TestCommAdminScopeMiddlewareRejectsInvalidIdentitySignature(t *testing.T) {
	cfg := middleware.NewCommScopeConfig("marketing", "marketing_")
	handler, err := middleware.NewCommAdminScopeMiddleware(cfg, "shared-secret")
	if err != nil {
		t.Fatalf("create middleware: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/templates/", handler, func(c *gin.Context) {
		c.Status(200)
	})

	request := httptest.NewRequest("GET", "/templates/", nil)
	request.Header.Set("X-Comm-Username", "wecredit.marketing@wecredit.co.in")
	request.Header.Set("X-Comm-Role", "marketing")
	request.Header.Set("X-Comm-Identity-Signature", "invalid")

	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusForbidden)
	}
}

func TestCommAdminScopeMiddlewareAcceptsSignedIdentity(t *testing.T) {
	const secret = "shared-secret"
	cfg := middleware.NewCommScopeConfig("marketing", "marketing_")
	handler, err := middleware.NewCommAdminScopeMiddleware(cfg, secret)
	if err != nil {
		t.Fatalf("create middleware: %v", err)
	}

	username := "marketing@wecredit.co.in"
	role := "marketing"

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/templates/", handler, func(c *gin.Context) {
		scope, ok := middleware.GetCommAdminScope(c)
		if !ok {
			t.Fatal("expected scope in context")
		}
		if scope.Username != username {
			t.Fatalf("username = %q, want %q", scope.Username, username)
		}
		c.Status(200)
	})

	request := httptest.NewRequest("GET", "/templates/", nil)
	request.Header.Set("X-Comm-Username", username)
	request.Header.Set("X-Comm-Role", role)
	request.Header.Set("X-Comm-Identity-Signature", middleware.SignCommIdentity(secret, username, role))

	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", response.Code, http.StatusOK, response.Body.String())
	}
}
