package handlers_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// Gin v1.10 allows a static /csv-fallback/lanes sibling next to /csv-fallback/:lane.
func TestCsvFallbackLanesRouteDoesNotConflictWithLaneParam(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	admin := r.Group("")
	admin.GET("/csv-fallback/lanes", func(c *gin.Context) { c.String(http.StatusOK, "list") })
	multi := admin.Group("/csv-fallback/:lane")
	multi.GET("/jobs", func(c *gin.Context) { c.String(http.StatusOK, c.Param("lane")) })

	list := httptest.NewRecorder()
	r.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/csv-fallback/lanes", nil))
	if list.Code != http.StatusOK || list.Body.String() != "list" {
		t.Fatalf("GET /csv-fallback/lanes = %d %q", list.Code, list.Body.String())
	}

	job := httptest.NewRecorder()
	r.ServeHTTP(job, httptest.NewRequest(http.MethodGet, "/csv-fallback/zapcash-rcs/jobs", nil))
	if job.Code != http.StatusOK || job.Body.String() != "zapcash-rcs" {
		t.Fatalf("GET /csv-fallback/zapcash-rcs/jobs = %d %q", job.Code, job.Body.String())
	}
}
