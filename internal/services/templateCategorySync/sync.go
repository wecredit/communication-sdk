package templateCategorySync

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/configurationcache"
	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/internal/models/apiModels"
	internalredis "github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/internal/services/apiServices"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	timesTemplateListPathDefault       = "/wa/v1/templates/get-list"
	AppConfigKeyWhatsappVendorBaseURLs = "WHATSAPP_VENDOR_BASE_URLS"
	defaultTimesTemplateListTimeoutSec = 60
	missingFromListingError            = "Template not returned by provider listing"
	utilityNotApprovedError            = "Utility template is not approved"
)

// vendorPanel is one Times/Pinnacle entry from AppConfig WHATSAPP_VENDOR_BASE_URLS.
// ApiID is credential-class — never log it.
type vendorPanel struct {
	ApiSource string `json:"api_source"`
	BaseURL   string `json:"base_url"`
	ApiID     string `json:"api_id"`
}

// SyncTimesAndPinnacle refreshes ProviderTemplateCategory / IsActive on WHATSAPP
// TemplateDetails rows for TIMES and PINNACLE vendors (hermis category checkers ported).
//
// Panel hosts come from Communication MySQL AppConfig key WHATSAPP_VENDOR_BASE_URLS
// (reloaded every run). Gated by WHATSAPP_TEMPLATE_SYNC_ENABLED=true.
func SyncTimesAndPinnacle() error {
	if database.DBtechWrite == nil {
		return fmt.Errorf("tech write DB not initialized")
	}
	enabled := strings.EqualFold(strings.TrimSpace(config.Configs.WhatsappTemplateSyncEnabled), "true")
	if !enabled {
		utils.Info("WhatsApp template category sync disabled (set WHATSAPP_TEMPLATE_SYNC_ENABLED=true)")
		return nil
	}

	pool, err := database.DBtechWrite.DB()
	if err != nil {
		return fmt.Errorf("get WhatsApp template sync database pool: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open WhatsApp template sync database session: %w", err)
	}
	defer conn.Close()

	// Use the writer session for both the lock and all database work. If the
	// session is lost, this run cannot continue writing under a released lock.
	var lockName string
	if err := conn.QueryRowContext(ctx, "SELECT CONCAT('wa-template-sync:', LEFT(SHA2(DATABASE(), 256), 47))").Scan(&lockName); err != nil {
		return fmt.Errorf("identify WhatsApp template sync database: %w", err)
	}
	var claimed sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", lockName).Scan(&claimed); err != nil {
		discardTemplateSyncConnection(conn)
		return fmt.Errorf("acquire WhatsApp template sync lock: %w", err)
	}
	if !claimed.Valid {
		return errors.New("MySQL returned NULL for WhatsApp template sync lock")
	}
	if claimed.Int64 == 0 {
		utils.Info("WhatsApp template category sync skipped: another SDK task owns the run lock")
		return nil
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var released sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&released); err != nil {
			discardTemplateSyncConnection(conn)
			utils.Error(fmt.Errorf("release WhatsApp template sync lock: %w", err))
		} else if !released.Valid || released.Int64 != 1 {
			discardTemplateSyncConnection(conn)
			utils.Error(errors.New("WhatsApp template sync database session no longer owns the run lock"))
		}
	}()

	db := database.DBtechWrite.Session(&gorm.Session{
		Context: context.Background(),
		Logger:  templateSyncLogger{database.DBtechWrite.Logger},
	})
	db.Statement.ConnPool = conn
	return runTemplateCategorySync(db)
}

type templateSyncLogger struct {
	logger.Interface
}

func (templateSyncLogger) ParamsFilter(_ context.Context, sql string, _ ...interface{}) (string, []interface{}) {
	return sql, nil
}

func discardTemplateSyncConnection(conn *sql.Conn) {
	// A session with an uncertain lock state must never return to the pool.
	_ = conn.Raw(func(interface{}) error { return driver.ErrBadConn })
}

func runTemplateCategorySync(db *gorm.DB) error {
	started := time.Now().UTC().Truncate(time.Millisecond)
	timesUpdated, timesErr := syncTimes(db)
	pinnacleUpdated, pinnacleErr := syncPinnacle(db)
	updated := timesUpdated + pinnacleUpdated
	utils.Info(fmt.Sprintf("WhatsApp template category sync finished: rows_touched=%d", updated))
	if updated > 0 {
		publishTemplateCacheInvalidation(db)
	}

	syncErr := errors.Join(timesErr, pinnacleErr)
	if !templateHealthEnabled() {
		return syncErr
	}
	return errors.Join(syncErr, sendTemplateHealthAlerts(db, started, updated, syncErr != nil))
}

func syncTimes(db *gorm.DB) (int, error) {
	local, err := loadLocalTemplateNames(db, variables.TIMES)
	if err != nil || len(local) == 0 {
		return 0, err
	}
	panels, err := loadVendorPanelsForSource(db, "times")
	if err != nil {
		return 0, err
	}
	if len(panels) == 0 && allowSingleHostFallback() {
		baseURL := timesTemplateListBaseURL()
		if baseURL == "" {
			return 0, errors.New("Times template list base URL not configured (TIMES_WP_TEMPLATE_LIST_BASE_URL or TIMES_WP_API_URL)")
		}
		panels = fallbackVendorPanels(baseURL, local)
	}
	endpoint := strings.TrimSpace(config.Configs.TimesWpTemplateListEndpoint)
	if endpoint == "" {
		endpoint = timesTemplateListPathDefault
	}
	return syncVendorPanels(db, variables.TIMES, local, panels, func(base, appID string) ([]TemplateCategoryRow, error) {
		return fetchTimesPanelTemplates(base+"/"+strings.TrimLeft(endpoint, "/"), appID)
	})
}

// TimesTemplateListHTTPTimeout reads TIMES_WP_TEMPLATE_LIST_TIMEOUT_SECONDS.
// Blank or non-positive values use 60 seconds. Values that cannot fit in a
// time.Duration are capped so the result stays positive.
func TimesTemplateListHTTPTimeout(raw string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || seconds <= 0 {
		seconds = defaultTimesTemplateListTimeoutSec
	}
	maxSeconds := int64(math.MaxInt64 / int64(time.Second))
	if int64(seconds) > maxSeconds {
		return time.Duration(maxSeconds) * time.Second
	}
	return time.Duration(seconds) * time.Second
}

func fetchTimesPanelTemplates(listURL, apiID string) ([]TemplateCategoryRow, error) {
	headers := map[string]string{
		"Authorization": apiID,
		"Content-Type":  "application/json",
	}

	payload := map[string]interface{}{
		"page_number": "",
		"page_size":   "",
	}

	apiResponse, err := utils.ApiHitWithTimeout("POST", listURL, headers, "", "", payload, variables.ContentTypeJSON, TimesTemplateListHTTPTimeout(config.Configs.TimesWpTemplateListTimeoutSeconds))
	if err != nil {
		return nil, err
	}

	if err := utils.ErrIfHTTPNotOK(apiResponse); err != nil {
		return nil, fmt.Errorf("Times template list: %w", err)
	}

	status, _ := apiResponse["status"].(bool)
	if !status {
		return nil, fmt.Errorf("list returned status=false")
	}

	resJSON, _ := apiResponse["res_json"].(map[string]interface{})
	templates, ok := resJSON["data"].([]interface{})
	if !ok {
		return nil, errors.New("Times template list response is missing a data array")
	}

	return parseAPITemplateList(templates), nil
}

func parseAPITemplateList(templates []interface{}) []TemplateCategoryRow {
	out := make([]TemplateCategoryRow, 0, len(templates))
	for _, item := range templates {
		tpl, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := tpl["name"].(string)
		category, _ := tpl["category"].(string)
		statusStr, _ := tpl["status"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}

		out = append(out, TemplateCategoryRow{Name: name, Category: category, Status: statusStr})
	}

	return out
}

func logVendorSyncStats(vendor string, apiTemplates, matched, skippedMissing int) {
	utils.Info(fmt.Sprintf("WhatsApp template category sync vendor=%s api_templates=%d matched=%d skipped_missing=%d",
		vendor, apiTemplates, matched, skippedMissing))
}

func syncPinnacle(db *gorm.DB) (int, error) {
	local, err := loadLocalTemplateNames(db, variables.PINNACLE)
	if err != nil || len(local) == 0 {
		return 0, err
	}
	apiKey := strings.TrimSpace(config.Configs.PinnacleWhatsappApiKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(config.Configs.PinnacleZapcashWhatsappApiKey)
	}
	if apiKey == "" {
		return 0, errors.New("Pinnacle API key not configured (PINNACLE_WP_API_KEY or PINNACLE_ZAPCASH_WHATSAPP_API_KEY)")
	}
	panels, err := loadVendorPanelsForSource(db, "pinnacle")
	if err != nil {
		return 0, err
	}
	if len(panels) == 0 && allowSingleHostFallback() {
		baseURL := strings.TrimSpace(config.Configs.PinnacleWhatsappTemplateListBaseUrl)
		if baseURL == "" {
			baseURL = strings.TrimSpace(config.Configs.PinnacleWhatsappBaseUrl)
		}
		if baseURL == "" {
			return 0, errors.New("PINNACLE_WP_TEMPLATE_LIST_BASE_URL (or PINNACLE_WP_BASE_URL) not configured")
		}
		panels = fallbackVendorPanels(baseURL, local)
	}
	headers := map[string]string{"apikey": apiKey, "Content-Type": "application/json"}
	return syncVendorPanels(db, variables.PINNACLE, local, panels, func(base, appID string) ([]TemplateCategoryRow, error) {
		return fetchPinnaclePanelTemplates(headers, base, appID)
	})
}

func fallbackVendorPanels(baseURL string, local map[string]map[string]struct{}) []vendorPanel {
	panels := make([]vendorPanel, 0, len(local))
	for appID := range local {
		panels = append(panels, vendorPanel{BaseURL: baseURL, ApiID: appID})
	}
	return panels
}

func syncVendorPanels(db *gorm.DB, vendor string, local map[string]map[string]struct{}, panels []vendorPanel, fetch func(string, string) ([]TemplateCategoryRow, error)) (int, error) {
	if len(panels) == 0 {
		return 0, fmt.Errorf("metric_name=whatsapp_template_sync_panels_empty vendor=%s: no panels in %s", vendor, AppConfigKeyWhatsappVendorBaseURLs)
	}
	pendingByApp, listingErr := listVendorTemplates(vendor, local, panels, fetch)
	appIDs := make([]string, 0, len(pendingByApp))
	for appID := range pendingByApp {
		appIDs = append(appIDs, appID)
	}
	sort.Strings(appIDs)

	syncRunAt := time.Now()
	var total int
	var writeErrs []error
	for _, appID := range appIDs {
		pending := pendingByApp[appID]
		n, err := flushCategoryUpdates(db, vendor, appID, pending, syncRunAt)
		total += n
		if err != nil {
			writeErrs = append(writeErrs, err)
		}
	}
	if err := errors.Join(append(writeErrs, listingErr)...); err != nil {
		return total, err
	}

	for _, appID := range appIDs {
		n, err := deactivateMissingTemplates(db, vendor, appID, local[appID], pendingByApp[appID])
		total += n
		if err != nil {
			writeErrs = append(writeErrs, err)
		}
	}
	return total, errors.Join(writeErrs...)
}

// listVendorTemplates keeps provider results separate even when two apps use
// the same template name. Apps without a configured panel are never inferred missing.
func listVendorTemplates(vendor string, local map[string]map[string]struct{}, panels []vendorPanel, fetch func(string, string) ([]TemplateCategoryRow, error)) (map[string]map[string]TemplateCategoryRow, error) {
	pendingByApp := make(map[string]map[string]TemplateCategoryRow)
	var apiTotal, matched, skippedMissing, failed int
	for _, panel := range panels {
		base := strings.TrimRight(strings.TrimSpace(panel.BaseURL), "/")
		appID := strings.TrimSpace(panel.ApiID)
		if base == "" || appID == "" {
			utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panel_failed_total vendor=%s base_url=%s: missing base_url or api_id", vendor, base))
			failed++
			continue
		}
		rows, err := fetch(base, appID)
		if err != nil {
			utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panel_failed_total vendor=%s base_url=%s: %v", vendor, base, err))
			failed++
			continue
		}
		seen, skipped := MergeTemplatesIntoPending(appID, local, pendingByApp, rows)
		apiTotal += seen
		skippedMissing += skipped
	}
	for _, pending := range pendingByApp {
		matched += len(pending)
	}
	logVendorSyncStats(vendor, apiTotal, matched, skippedMissing)
	if failed > 0 {
		return pendingByApp, fmt.Errorf("%s template sync: %d of %d panel(s) failed", vendor, failed, len(panels))
	}
	return pendingByApp, nil
}

func fetchPinnaclePanelTemplates(headers map[string]string, baseURL, appID string) ([]TemplateCategoryRow, error) {
	nextURL := strings.TrimRight(baseURL, "/") + "/" + strings.Trim(appID, "/") + "/message_templates"
	var out []TemplateCategoryRow
	gotPage := false
	for nextURL != "" {
		apiResponse, err := utils.ApiHit("GET", nextURL, headers, "", "", nil, variables.ContentTypeJSON)
		if err != nil {
			return out, err
		}

		if err := utils.ErrIfHTTPNotOK(apiResponse); err != nil {
			return out, fmt.Errorf("Pinnacle template list: %w", err)
		}

		gotPage = true
		page, ok := apiResponse["data"].([]interface{})
		if !ok {
			return out, errors.New("Pinnacle template list response is missing a data array")
		}
		out = append(out, parseAPITemplateList(page)...)
		paging, _ := apiResponse["paging"].(map[string]interface{})
		next, _ := paging["next"].(string)
		nextURL, err = SanitizePagingNext(baseURL, next)
		if err != nil {
			return out, err
		}
	}
	if !gotPage {
		return nil, fmt.Errorf("no response pages")
	}
	return out, nil
}

// SanitizePagingNext allows following vendor paging.next only when scheme+host match baseURL.
// Empty next returns "". Rejects credential forwarding to an arbitrary host.
func SanitizePagingNext(baseURL, next string) (string, error) {
	next = strings.TrimSpace(next)
	if next == "" {
		return "", nil
	}

	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return "", fmt.Errorf("invalid paging base URL")
	}

	u, err := url.Parse(next)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid paging next URL")
	}

	if u.Scheme != "https" && u.Scheme != "http" {
		return "", fmt.Errorf("paging next rejected: unsupported scheme %q", u.Scheme)
	}

	if !strings.EqualFold(base.Scheme, u.Scheme) || !strings.EqualFold(base.Host, u.Host) {
		return "", fmt.Errorf("paging next rejected: host %q does not match base %q", u.Host, base.Host)
	}

	return u.String(), nil
}

func allowSingleHostFallback() bool {
	return strings.EqualFold(strings.TrimSpace(config.Configs.WhatsappTemplateSyncAllowSingleHostFallback), "true")
}

// loadVendorPanelsForSource reloads AppConfig WHATSAPP_VENDOR_BASE_URLS every call.
func loadVendorPanelsForSource(db *gorm.DB, apiSource string) ([]vendorPanel, error) {
	all, err := loadVendorPanels(db)
	if err != nil {
		return nil, err
	}

	want := strings.ToLower(strings.TrimSpace(apiSource))
	out := make([]vendorPanel, 0, len(all))

	for _, p := range all {
		if strings.ToLower(strings.TrimSpace(p.ApiSource)) == want {
			out = append(out, p)
		}
	}

	return out, nil
}

func loadVendorPanels(db *gorm.DB) ([]vendorPanel, error) {
	raw, err := fetchAppConfigValue(db, AppConfigKeyWhatsappVendorBaseURLs)
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}

	return ParseVendorPanelsJSON(raw)
}

// ParseVendorPanelsJSON parses AppConfig JSON (exported for tests). Never logs raw.
func ParseVendorPanelsJSON(raw string) ([]vendorPanel, error) {
	var panels []vendorPanel
	if err := json.Unmarshal([]byte(raw), &panels); err != nil {
		return nil, fmt.Errorf("invalid %s JSON: %w", AppConfigKeyWhatsappVendorBaseURLs, err)
	}

	return panels, nil
}

func fetchAppConfigValue(db *gorm.DB, configKey string) (string, error) {
	table := strings.TrimSpace(config.Configs.AppConfigTableName)
	if table == "" {
		table = "AppConfig"
	}

	var value string
	query := fmt.Sprintf("SELECT ConfigValue FROM %s WHERE ConfigKey = ? LIMIT 1", table)
	err := db.Raw(query, configKey).Scan(&value).Error
	if err != nil {
		return "", fmt.Errorf("fetch AppConfig %s: %w", configKey, err)
	}

	return value, nil
}

// ApplyCategoryUpdateResult is exported for unit tests of hermis parity rules.
type ApplyCategoryUpdateResult struct {
	ProviderCategory string
	IsActive         bool
	Error            string
	TouchCategoryOn  bool
}

// CanRestoreUtility reports whether the provider result permits recovery of a sync-deactivated template.
func (r ApplyCategoryUpdateResult) CanRestoreUtility() bool {
	return r.IsActive && strings.EqualFold(r.ProviderCategory, "UTILITY")
}

// ComputeCategoryUpdate mirrors hermis update_template_utility_status semantics.
// UTILITY-named templates that Meta reclassifies away from UTILITY stay updated
// on ProviderTemplateCategory but are forced inactive so they are not dispatched.
func ComputeCategoryUpdate(templateName, apiCategory, apiStatus string) ApplyCategoryUpdateResult {
	category := strings.TrimSpace(apiCategory)
	status := strings.ToUpper(strings.TrimSpace(apiStatus))
	isActive := status == "APPROVED"
	errMsg := ""
	touch := false

	if strings.Contains(strings.ToLower(templateName), "utility") && !strings.EqualFold(category, "UTILITY") {
		errMsg = fmt.Sprintf("Template changes Utility to %s category", category)
		touch = true
		isActive = false
	} else if !isActive {
		errMsg = "Template is not approved by the provider"
		if strings.EqualFold(category, "UTILITY") {
			errMsg = utilityNotApprovedError
		}
	}

	return ApplyCategoryUpdateResult{
		ProviderCategory: category,
		IsActive:         isActive,
		Error:            errMsg,
		TouchCategoryOn:  touch,
	}
}

func applyCategoryUpdate(db *gorm.DB, vendor, appID, templateName, apiCategory, apiStatus string) (int, error) {
	computed := ComputeCategoryUpdate(templateName, apiCategory, apiStatus)
	return applyBatchCategoryUpdate(db, vendor, appID, []string{templateName}, computed, time.Now())
}

// deactivateMissingTemplates handles provider APIs that omit inactive or
// deleted templates from their listing. This must only run after every panel
// for the vendor succeeds, otherwise a failed panel would make valid rows look
// absent. Existing provider category metadata is intentionally preserved.
func deactivateMissingTemplates(db *gorm.DB, vendor, appID string, local map[string]struct{}, pending map[string]TemplateCategoryRow) (int, error) {
	names := MissingTemplateNames(local, pending)
	if len(names) == 0 {
		return 0, nil
	}

	updates := map[string]interface{}{
		"IsActive": false, "Error": missingFromListingError, "UpdatedOn": time.Now(), "UpdatedBy": categorySyncUpdatedBy,
	}
	if templateHealthEnabled() {
		markSyncDeactivation(updates)
	}
	result := templateAccountQuery(db, vendor, appID, names).
		Where("(IsActive <> 0 OR NOT (Error <=> ?))", missingFromListingError).
		Updates(updates)
	if result.Error != nil {
		return 0, fmt.Errorf("deactivate missing %s templates: %w", vendor, result.Error)
	}

	utils.Info(fmt.Sprintf("WhatsApp template category sync vendor=%s missing_from_listing=%d deactivated=%d", vendor, len(names), result.RowsAffected))
	return int(result.RowsAffected), nil
}

func timesTemplateListBaseURL() string {
	return config.TimesTemplateListBaseURL(config.Configs.TimesWpTemplateListBaseUrl, config.Configs.TimesWpApiUrl)
}

func publishTemplateCacheInvalidation(db *gorm.DB) {
	if strings.TrimSpace(config.Configs.ConfigurationVersionTable) == "" {
		return
	}

	version, err := configurationcache.IncrementTemplateVersion(db, config.Configs.ConfigurationVersionTable)
	if err != nil {
		utils.Error(fmt.Errorf("template category sync: increment version: %v", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := configurationcache.PublishTemplateInvalidation(ctx, internalredis.RDB, config.Configs.Environment, version); err != nil {
		utils.Error(fmt.Errorf("template category sync: publish invalidation: %v", err))
		return
	}

	utils.Info(fmt.Sprintf("template category sync: cache invalidation published version=%d", version))
}

func templateHealthEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(config.Configs.WhatsappTemplateHealthEnabled), "true")
}

const (
	teamsTemplateAlertTimeout    = 15 * time.Second
	teamsTemplateAlertMaxBytes   = 28 * 1024
	teamsTemplateAlertAttempts   = 3
	teamsTemplateHealthDashboard = "[Open template health dashboard](https://admin.wecredit.click/admin/template-management/whatsapp-template-health/)"
)

var errTemplateTeamsCardTooLarge = errors.New("Teams template card exceeds the payload limit")

type templateTeamsCard struct {
	Schema       string                   `json:"$schema"`
	Type         string                   `json:"type"`
	Version      string                   `json:"version"`
	FallbackText string                   `json:"fallbackText"`
	MSTeams      map[string]string        `json:"msteams"`
	Body         []map[string]interface{} `json:"body"`
}

func sendTemplateHealthAlerts(db *gorm.DB, syncStarted time.Time, updated int, syncFailed bool) error {
	webhook := strings.TrimSpace(config.Configs.TeamsWeCreditWebhookUrl)
	if webhook == "" {
		return nil
	}

	var changeErr error
	if updated > 0 {
		changeErr = sendTemplateChangeAlert(db, webhook, syncStarted)
	}

	templateService := apiServices.TemplateService{ReadDB: db}
	summary, err := templateService.GetWhatsappTemplateHealthSummary(categorySyncClient, "", "")
	if err != nil {
		return errors.Join(changeErr, fmt.Errorf("read WhatsApp template inventory for Teams: %w", err))
	}
	var inventory []templateInventoryRow
	for _, process := range summary {
		for _, vendor := range process.Vendors {
			inventory = append(inventory, templateInventoryRow{process: process.Process, WhatsappTemplateHealthVendorSummary: vendor})
		}
	}
	if err := sendTemplateTeamsCards(webhook, inventory, func(rows []templateInventoryRow) templateTeamsCard {
		return buildTemplateSummaryCard(rows, syncStarted, syncFailed)
	}); err != nil {
		return errors.Join(changeErr, fmt.Errorf("post WhatsApp template inventory card: %w", err))
	}
	return changeErr
}

func sendTemplateChangeAlert(db *gorm.DB, webhook string, syncStarted time.Time) error {
	var changes []apiModels.WhatsappTemplateHealthItem
	err := db.Table(config.Configs.TemplateDetailsTable).
		Select("Id, COALESCE(Process, '') AS Process, COALESCE(Vendor, '') AS Vendor, TemplateName, COALESCE(Error, '') AS Error").
		Where("Client = ? AND Channel = ? AND IsActive = 0 AND CategorySyncDeactivatedOn >= ?", categorySyncClient, variables.WhatsApp, syncStarted).
		Order("Process ASC, Vendor ASC, TemplateName ASC, Id ASC").Scan(&changes).Error
	if err != nil {
		return fmt.Errorf("read WhatsApp templates deactivated by category sync: %w", err)
	}
	if len(changes) == 0 {
		return nil
	}

	if err := sendTemplateTeamsCards(webhook, changes, buildTemplateChangeCard); err != nil {
		return fmt.Errorf("post WhatsApp template change card: %w", err)
	}
	return nil
}

func buildTemplateChangeCard(changes []apiModels.WhatsappTemplateHealthItem) templateTeamsCard {
	body := []map[string]interface{}{
		{"type": "TextBlock", "size": "Medium", "weight": "Bolder", "color": "accent", "wrap": true, "text": "WhatsApp templates deactivated — WeCredit"},
		{"type": "TextBlock", "size": "Small", "spacing": "Small", "wrap": true, "text": teamsTemplateHealthDashboard},
	}
	// Group within each card so a large process/vendor can span multiple messages.
	for start := 0; start < len(changes); {
		first := changes[start]
		end := start + 1
		for end < len(changes) && changes[end].Process == first.Process && changes[end].Vendor == first.Vendor {
			end++
		}
		body = append(body, map[string]interface{}{
			"type": "TextBlock", "text": first.Process + " · " + templateVendorLabel(first.Vendor), "size": "Small", "weight": "Bolder", "wrap": true, "spacing": "Small",
		})
		rows := make([][]teamsTableCell, 0, end-start)
		for _, change := range changes[start:end] {
			reason := change.Error
			switch change.Error {
			case "", "Template changes Utility to MARKETING category":
				reason = "UTILITY → MARKETING"
			case missingFromListingError:
				reason = "Missing from provider list"
			}
			rows = append(rows, []teamsTableCell{
				{text: change.TemplateName},
				{text: reason},
				{text: "Active → Inactive", color: "attention"},
			})
		}
		body = append(body, teamsGridTable([]int{6, 3, 3}, []teamsTableCell{
			{text: "Template"}, {text: "Reason"}, {text: "Active status"},
		}, rows))
		start = end
	}
	return templateTeamsCard{Schema: "http://adaptivecards.io/schemas/adaptive-card.json", Type: "AdaptiveCard", Version: "1.5", FallbackText: "WeCredit WhatsApp template deactivations are available in the template health dashboard.", MSTeams: map[string]string{"width": "Full"}, Body: body}
}

type templateInventoryRow struct {
	process string
	apiModels.WhatsappTemplateHealthVendorSummary
}

func buildTemplateSummaryCard(summary []templateInventoryRow, syncStarted time.Time, syncFailed bool) templateTeamsCard {
	ist := time.FixedZone("IST", 5*60*60+30*60)
	run := "Sync started " + syncStarted.In(ist).Format("02 Jan 2006 15:04 MST")
	if syncFailed {
		run += " · Finished with errors"
	}
	body := []map[string]interface{}{
		{"type": "TextBlock", "size": "Large", "weight": "Bolder", "wrap": true, "text": "WhatsApp template inventory — WeCredit"},
		{"type": "TextBlock", "wrap": true, "text": run},
		{"type": "TextBlock", "size": "Small", "spacing": "Small", "wrap": true, "text": teamsTemplateHealthDashboard},
	}
	if len(summary) == 0 {
		body = append(body, map[string]interface{}{"type": "TextBlock", "wrap": true, "text": "No WhatsApp templates are configured."})
	} else {
		widths := []int{4, 3, 2, 2, 2}
		rows := make([][]teamsTableCell, 0, len(summary))
		for _, row := range summary {
			active := teamsTableCell{text: fmt.Sprint(row.ActiveTemplates), align: "right"}
			switch {
			case row.ActiveTemplates == 0:
				active.text += " · Critical"
				active.color = "attention"
			case row.ActiveTemplates < 5:
				active.text += " · Low"
				active.color = "warning"
			}
			active.bold = active.color != ""
			rows = append(rows, []teamsTableCell{
				{text: row.process, color: active.color, bold: active.bold},
				{text: templateVendorLabel(row.Vendor), color: active.color, bold: active.bold},
				active,
				{text: fmt.Sprint(row.InactiveTemplates), align: "right"},
				{text: fmt.Sprint(row.TotalTemplates), align: "right"},
			})
		}
		body = append(body, teamsGridTable(widths, []teamsTableCell{
			{text: "Process"}, {text: "Vendor"}, {text: "Active", align: "right"}, {text: "Inactive", align: "right"}, {text: "Total", align: "right"},
		}, rows))
	}
	return templateTeamsCard{Schema: "http://adaptivecards.io/schemas/adaptive-card.json", Type: "AdaptiveCard", Version: "1.5", FallbackText: "WeCredit WhatsApp template counts by process are available in the template health dashboard.", MSTeams: map[string]string{"width": "Full"}, Body: body}
}

func templateVendorLabel(vendor string) string {
	if strings.TrimSpace(vendor) == "" {
		return "Unspecified"
	}
	return vendor
}

type teamsTableCell struct {
	text  string
	color string
	align string
	bold  bool
}

func teamsGridTable(widths []int, headings []teamsTableCell, data [][]teamsTableCell) map[string]interface{} {
	columns := make([]map[string]int, 0, len(widths))
	for _, width := range widths {
		columns = append(columns, map[string]int{"width": width})
	}
	rows := make([]map[string]interface{}, 0, len(data)+1)
	rows = append(rows, teamsGridRow(headings, true))
	for _, cells := range data {
		rows = append(rows, teamsGridRow(cells, false))
	}
	return map[string]interface{}{
		"type": "Table", "columns": columns, "rows": rows, "firstRowAsHeaders": true,
		"showGridLines": true, "gridStyle": "emphasis", "verticalCellContentAlignment": "center", "spacing": "Small",
	}
}

func teamsGridRow(cells []teamsTableCell, header bool) map[string]interface{} {
	items := make([]map[string]interface{}, 0, len(cells))
	for _, cell := range cells {
		block := map[string]interface{}{"type": "TextBlock", "text": cell.text, "size": "Small", "wrap": true}
		if header || cell.bold {
			block["weight"] = "Bolder"
		}
		if cell.color != "" {
			block["color"] = cell.color
		}
		if cell.align != "" {
			block["horizontalAlignment"] = cell.align
		}
		item := map[string]interface{}{"type": "TableCell", "items": []map[string]interface{}{block}}
		if header {
			item["style"] = "emphasis"
		}
		items = append(items, item)
	}
	row := map[string]interface{}{"type": "TableRow", "cells": items}
	if header {
		row["style"] = "emphasis"
	}
	return row
}

func sendTemplateTeamsCards[T any](webhook string, rows []T, buildCard func([]T) templateTeamsCard) error {
	err := sendTemplateTeamsCard(webhook, buildCard(rows))
	// The size check runs before posting, so splitting cannot resend a posted card.
	if err != errTemplateTeamsCardTooLarge || len(rows) < 2 {
		return err
	}
	middle := len(rows) / 2
	return errors.Join(
		sendTemplateTeamsCards(webhook, rows[:middle], buildCard),
		sendTemplateTeamsCards(webhook, rows[middle:], buildCard),
	)
}

func sendTemplateTeamsCard(webhook string, card templateTeamsCard) error {
	payload := map[string]interface{}{"type": "message", "attachments": []map[string]interface{}{{"contentType": "application/vnd.microsoft.card.adaptive", "contentUrl": nil, "content": card}}}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode Teams card: %w", err)
	}

	if len(body) > teamsTemplateAlertMaxBytes {
		return errTemplateTeamsCardTooLarge
	}

	client := &http.Client{Timeout: teamsTemplateAlertTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var lastErr error
	for attempt := 1; attempt <= teamsTemplateAlertAttempts; attempt++ {
		req, reqErr := http.NewRequest(http.MethodPost, webhook, bytes.NewReader(body))
		if reqErr != nil {
			return fmt.Errorf("build Teams request")
		}
		req.Header.Set("Content-Type", "application/json")
		resp, reqErr := client.Do(req)
		if reqErr != nil {
			lastErr = fmt.Errorf("Teams request failed")
		} else {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted {
				return nil
			}
			lastErr = fmt.Errorf("Teams webhook returned HTTP %d", resp.StatusCode)
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusInternalServerError && resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusGatewayTimeout {
				break
			}
		}

		if attempt < teamsTemplateAlertAttempts {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
	}
	return lastErr
}
