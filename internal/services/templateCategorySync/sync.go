package templateCategorySync

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/configurationcache"
	"github.com/wecredit/communication-sdk/internal/database"
	internalredis "github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

const (
	timesTemplateListPathDefault       = "/wa/v1/templates/get-list"
	AppConfigKeyWhatsappVendorBaseURLs = "WHATSAPP_VENDOR_BASE_URLS"
	defaultTimesTemplateListTimeoutSec = 60
	missingFromListingError            = "Template not returned by provider listing"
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

	var updated int
	var runErrs []string

	if n, err := syncTimes(); err != nil {
		utils.Error(fmt.Errorf("Times template category sync: %v", err))
		runErrs = append(runErrs, err.Error())
	} else {
		updated += n
	}

	if n, err := syncPinnacle(); err != nil {
		utils.Error(fmt.Errorf("Pinnacle template category sync: %v", err))
		runErrs = append(runErrs, err.Error())
	} else {
		updated += n
	}

	utils.Info(fmt.Sprintf("WhatsApp template category sync finished: rows_touched=%d", updated))
	if updated > 0 {
		publishTemplateCacheInvalidation()
	}

	if len(runErrs) > 0 {
		return fmt.Errorf("WhatsApp template category sync incomplete: %s", strings.Join(runErrs, "; "))
	}

	return nil
}

func syncTimes() (int, error) {
	local, err := loadLocalTemplateNames(variables.TIMES)
	if err != nil {
		return 0, err
	}

	if len(local) == 0 {
		utils.Info("Times template sync: no local TemplateDetails names for vendor=TIMES")
		return 0, nil
	}

	panels, err := loadVendorPanelsForSource("times")
	if err != nil {
		return 0, err
	}
	if len(panels) == 0 {
		if allowSingleHostFallback() {
			utils.Info("Times template sync: AppConfig panels empty; using single-host fallback (UAT flag)")
			return syncTimesSingleHostFallback(local)
		}
		utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panels_empty vendor=times: no AppConfig panels"))
		return 0, fmt.Errorf("Times panels empty in AppConfig %s (set WHATSAPP_TEMPLATE_SYNC_ALLOW_SINGLE_HOST_FALLBACK=true only for UAT)", AppConfigKeyWhatsappVendorBaseURLs)
	}

	endpoint := strings.TrimSpace(config.Configs.TimesWpTemplateListEndpoint)
	if endpoint == "" {
		endpoint = timesTemplateListPathDefault
	}

	syncRunAt := time.Now()
	pending := make(map[string]TemplateCategoryRow)
	var apiTotal, skippedMissing, failed int
	for _, panel := range panels {
		base := strings.TrimRight(strings.TrimSpace(panel.BaseURL), "/")
		if base == "" || strings.TrimSpace(panel.ApiID) == "" {
			utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panel_failed_total vendor=times base_url=%s: missing base_url or api_id", base))
			failed++
			continue
		}

		listURL := base + "/" + strings.TrimLeft(endpoint, "/")
		rows, panelErr := fetchTimesPanelTemplates(listURL, panel.ApiID)

		if panelErr != nil {
			utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panel_failed_total vendor=times base_url=%s: %v", base, panelErr))
			failed++
			continue
		}
		seen, skipped := MergeTemplatesIntoPending(local, pending, rows)
		apiTotal += seen
		skippedMissing += skipped
	}

	logVendorSyncStats(variables.TIMES, apiTotal, len(pending), skippedMissing)
	total, flushErr := flushCategoryUpdates(variables.TIMES, pending, syncRunAt)
	if flushErr != nil {
		return total, flushErr
	}

	if failed > 0 {
		return total, fmt.Errorf("Times template sync: %d of %d panel(s) failed", failed, len(panels))
	}

	missing, missingErr := deactivateMissingTemplates(variables.TIMES, local, pending)
	if missingErr != nil {
		return total, missingErr
	}
	total += missing

	return total, nil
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
	templates, _ := resJSON["data"].([]interface{})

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

func syncTimesSingleHostFallback(local map[string]struct{}) (int, error) {
	baseURL := timesTemplateListBaseURL()
	if baseURL == "" {
		return 0, fmt.Errorf("Times template list base URL not configured (TIMES_WP_TEMPLATE_LIST_BASE_URL or TIMES_WP_API_URL)")
	}
	endpoint := strings.TrimSpace(config.Configs.TimesWpTemplateListEndpoint)
	if endpoint == "" {
		endpoint = timesTemplateListPathDefault
	}
	listURL := strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(endpoint, "/")

	appIDs, err := distinctAppIDs(variables.TIMES)
	if err != nil {
		return 0, err
	}
	if len(appIDs) == 0 {
		utils.Info("Times template sync fallback: no TemplateDetails AppId values")
		return 0, nil
	}

	syncRunAt := time.Now()
	pending := make(map[string]TemplateCategoryRow)
	var apiTotal, skippedMissing, failed int
	for _, appID := range appIDs {
		rows, panelErr := fetchTimesPanelTemplates(listURL, appID)
		if panelErr != nil {
			utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panel_failed_total vendor=times base_url=%s: %v", baseURL, panelErr))
			failed++
			continue
		}

		seen, skipped := MergeTemplatesIntoPending(local, pending, rows)
		apiTotal += seen
		skippedMissing += skipped
	}

	logVendorSyncStats(variables.TIMES, apiTotal, len(pending), skippedMissing)
	total, flushErr := flushCategoryUpdates(variables.TIMES, pending, syncRunAt)
	if flushErr != nil {
		return total, flushErr
	}

	if failed > 0 {
		return total, fmt.Errorf("Times single-host fallback: %d of %d AppId(s) failed", failed, len(appIDs))
	}

	missing, missingErr := deactivateMissingTemplates(variables.TIMES, local, pending)
	if missingErr != nil {
		return total, missingErr
	}
	total += missing

	return total, nil
}

func syncPinnacle() (int, error) {
	local, err := loadLocalTemplateNames(variables.PINNACLE)
	if err != nil {
		return 0, err
	}

	if len(local) == 0 {
		utils.Info("Pinnacle template sync: no local TemplateDetails names for vendor=PINNACLE")
		return 0, nil
	}

	apiKey := strings.TrimSpace(config.Configs.PinnacleWhatsappApiKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(config.Configs.PinnacleZapcashWhatsappApiKey)
	}

	if apiKey == "" {
		return 0, fmt.Errorf("Pinnacle API key not configured (PINNACLE_WP_API_KEY or PINNACLE_ZAPCASH_WHATSAPP_API_KEY)")
	}

	panels, err := loadVendorPanelsForSource("pinnacle")
	if err != nil {
		return 0, err
	}

	if len(panels) == 0 {
		if allowSingleHostFallback() {
			utils.Info("Pinnacle template sync: AppConfig panels empty; using TemplateDetails AppIds + list base (UAT flag)")
			return syncPinnacleSingleHostFallback(apiKey, local)
		}

		utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panels_empty vendor=pinnacle: no AppConfig panels"))
		return 0, fmt.Errorf("Pinnacle panels empty in AppConfig %s (set WHATSAPP_TEMPLATE_SYNC_ALLOW_SINGLE_HOST_FALLBACK=true only for UAT)", AppConfigKeyWhatsappVendorBaseURLs)
	}

	headers := map[string]string{
		"apikey":       apiKey,
		"Content-Type": "application/json",
	}

	syncRunAt := time.Now()
	pending := make(map[string]TemplateCategoryRow)
	var apiTotal, skippedMissing, failed int
	for _, panel := range panels {
		base := strings.TrimRight(strings.TrimSpace(panel.BaseURL), "/")
		appID := strings.TrimSpace(panel.ApiID)
		if base == "" || appID == "" {
			utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panel_failed_total vendor=pinnacle base_url=%s: missing base_url or api_id", base))
			failed++
			continue
		}

		rows, panelErr := fetchPinnaclePanelTemplates(headers, base, appID)
		if panelErr != nil {
			utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panel_failed_total vendor=pinnacle base_url=%s: %v", base, panelErr))
			failed++
			continue
		}

		seen, skipped := MergeTemplatesIntoPending(local, pending, rows)
		apiTotal += seen
		skippedMissing += skipped
	}

	logVendorSyncStats(variables.PINNACLE, apiTotal, len(pending), skippedMissing)
	total, flushErr := flushCategoryUpdates(variables.PINNACLE, pending, syncRunAt)
	if flushErr != nil {
		return total, flushErr
	}

	if failed > 0 {
		return total, fmt.Errorf("Pinnacle template sync: %d of %d panel(s) failed", failed, len(panels))
	}

	missing, missingErr := deactivateMissingTemplates(variables.PINNACLE, local, pending)
	if missingErr != nil {
		return total, missingErr
	}
	total += missing

	return total, nil
}

func syncPinnacleSingleHostFallback(apiKey string, local map[string]struct{}) (int, error) {
	baseURL := strings.TrimSpace(config.Configs.PinnacleWhatsappTemplateListBaseUrl)
	if baseURL == "" {
		baseURL = strings.TrimSpace(config.Configs.PinnacleWhatsappBaseUrl)
	}

	if baseURL == "" {
		return 0, fmt.Errorf("PINNACLE_WP_TEMPLATE_LIST_BASE_URL (or PINNACLE_WP_BASE_URL) not configured")
	}

	appIDs, err := distinctAppIDs(variables.PINNACLE)
	if err != nil {
		return 0, err
	}

	if len(appIDs) == 0 {
		utils.Info("Pinnacle template sync fallback: no TemplateDetails AppId values")
		return 0, nil
	}

	headers := map[string]string{
		"apikey":       apiKey,
		"Content-Type": "application/json",
	}
	base := strings.TrimRight(baseURL, "/")
	syncRunAt := time.Now()
	pending := make(map[string]TemplateCategoryRow)

	var apiTotal, skippedMissing, failed int
	for _, appID := range appIDs {
		rows, panelErr := fetchPinnaclePanelTemplates(headers, base, appID)
		if panelErr != nil {
			utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_panel_failed_total vendor=pinnacle base_url=%s: %v", base, panelErr))
			failed++
			continue
		}

		seen, skipped := MergeTemplatesIntoPending(local, pending, rows)
		apiTotal += seen
		skippedMissing += skipped
	}

	logVendorSyncStats(variables.PINNACLE, apiTotal, len(pending), skippedMissing)
	total, flushErr := flushCategoryUpdates(variables.PINNACLE, pending, syncRunAt)
	if flushErr != nil {
		return total, flushErr
	}

	if failed > 0 {
		return total, fmt.Errorf("Pinnacle single-host fallback: %d of %d AppId(s) failed", failed, len(appIDs))
	}

	missing, missingErr := deactivateMissingTemplates(variables.PINNACLE, local, pending)
	if missingErr != nil {
		return total, missingErr
	}
	total += missing

	return total, nil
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
		page, _ := apiResponse["data"].([]interface{})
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
func loadVendorPanelsForSource(apiSource string) ([]vendorPanel, error) {
	all, err := loadVendorPanels()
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

func loadVendorPanels() ([]vendorPanel, error) {
	raw, err := fetchAppConfigValue(AppConfigKeyWhatsappVendorBaseURLs)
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

func fetchAppConfigValue(configKey string) (string, error) {
	db := database.DBtechWrite
	if db == nil {
		db = database.DBtechRead
	}

	if db == nil {
		return "", fmt.Errorf("communication database is not initialized")
	}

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

func distinctAppIDs(vendor string) ([]string, error) {
	var appIDs []string
	err := database.DBtechWrite.Table(config.Configs.TemplateDetailsTable).
		Where("Client = ? AND Channel = ? AND Vendor = ? AND AppId IS NOT NULL AND AppId <> ''", categorySyncClient, variables.WhatsApp, vendor).
		Distinct("AppId").
		Pluck("AppId", &appIDs).Error
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(appIDs))
	seen := map[string]struct{}{}

	for _, raw := range appIDs {
		id := strings.TrimSpace(raw)

		if id == "" {
			continue
		}

		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}

	return out, nil
}

// ApplyCategoryUpdateResult is exported for unit tests of hermis parity rules.
type ApplyCategoryUpdateResult struct {
	ProviderCategory string
	IsActive         bool
	Error            string
	TouchCategoryOn  bool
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
	}

	return ApplyCategoryUpdateResult{
		ProviderCategory: category,
		IsActive:         isActive,
		Error:            errMsg,
		TouchCategoryOn:  touch,
	}
}

func applyCategoryUpdate(vendor, templateName, apiCategory, apiStatus string) (int, error) {
	// Hermis updates by template_name only with no advisory/mutation lock against
	// admin template APIs — same last-writer-wins columns here. Batch failure fallback uses time.Now().
	computed := ComputeCategoryUpdate(templateName, apiCategory, apiStatus)
	var touchedAt *time.Time
	if computed.TouchCategoryOn {
		now := time.Now()
		touchedAt = &now
	}
	updates := CategoryUpdatesMap(computed, touchedAt)
	changedSQL, changedArgs := CategoryChangedPredicate(computed)

	res := database.DBtechWrite.Table(config.Configs.TemplateDetailsTable).
		Where("Client = ? AND Channel = ? AND Vendor = ? AND TemplateName = ?", categorySyncClient, variables.WhatsApp, vendor, templateName).
		Where(changedSQL, changedArgs...).
		Updates(updates)
	if res.Error != nil {
		return 0, res.Error
	}

	return int(res.RowsAffected), nil
}

// deactivateMissingTemplates handles provider APIs that omit inactive or
// deleted templates from their listing. This must only run after every panel
// for the vendor succeeds, otherwise a failed panel would make valid rows look
// absent. Existing provider category metadata is intentionally preserved.
func deactivateMissingTemplates(vendor string, local map[string]struct{}, pending map[string]TemplateCategoryRow) (int, error) {
	names := MissingTemplateNames(local, pending)
	if len(names) == 0 {
		return 0, nil
	}

	res := database.DBtechWrite.Table(config.Configs.TemplateDetailsTable).
		Where("Client = ? AND Channel = ? AND Vendor = ? AND TemplateName IN ?", categorySyncClient, variables.WhatsApp, vendor, names).
		Where("(IsActive <> 0 OR NOT (Error <=> ?))", missingFromListingError).
		Updates(map[string]interface{}{
			"IsActive":  false,
			"Error":     missingFromListingError,
			"UpdatedOn": time.Now(),
			"UpdatedBy": categorySyncUpdatedBy,
		})
	if res.Error != nil {
		return 0, fmt.Errorf("deactivate missing %s templates: %w", vendor, res.Error)
	}

	utils.Info(fmt.Sprintf("WhatsApp template category sync vendor=%s missing_from_listing=%d deactivated=%d", vendor, len(names), res.RowsAffected))
	return int(res.RowsAffected), nil
}

func timesTemplateListBaseURL() string {
	return config.TimesTemplateListBaseURL(config.Configs.TimesWpTemplateListBaseUrl, config.Configs.TimesWpApiUrl)
}

func publishTemplateCacheInvalidation() {
	if database.DBtechWrite == nil || strings.TrimSpace(config.Configs.ConfigurationVersionTable) == "" {
		return
	}

	version, err := configurationcache.IncrementTemplateVersion(database.DBtechWrite, config.Configs.ConfigurationVersionTable)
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
