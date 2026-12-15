package database

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

const (
	whatsappTemplateCatalogTTL  = 45 * time.Second
	defaultWhatsappClient       = "wecredit"
	whatsappChannel             = "WHATSAPP"
	defaultTemplateDetailsTable = "TemplateDetails"
)

// WhatsappTemplateCatalogRow is one active TemplateDetails row for RR.
type WhatsappTemplateCatalogRow struct {
	Id           int64  `gorm:"column:Id"`
	TemplateName string `gorm:"column:TemplateName"`
	Vendor       string `gorm:"column:Vendor"`
	AppId        string `gorm:"column:AppId"`
	Link         string `gorm:"column:Link"`
}

type whatsappTemplateCatalogCacheEntry struct {
	rows      []WhatsappTemplateCatalogRow
	expiresAt time.Time
}

var (
	whatsappTemplateCatalogMu        sync.Mutex
	whatsappTemplateCatalogCache     = map[string]whatsappTemplateCatalogCacheEntry{}
	whatsappTemplateCatalogFetch     = fetchWhatsappTemplateCatalogFromDB
	whatsappTemplateDetailsTableName = defaultTemplateDetailsTable
)

// SetWhatsappTemplateDetailsTableName configures the TemplateDetails table used by the catalog reader.
func SetWhatsappTemplateDetailsTableName(tableName string) {
	tableName = strings.TrimSpace(tableName)
	if tableName == "" {
		tableName = defaultTemplateDetailsTable
	}
	whatsappTemplateCatalogMu.Lock()
	whatsappTemplateDetailsTableName = tableName
	whatsappTemplateCatalogMu.Unlock()
}

func whatsappTemplateCatalogCacheKey(client, process string) string {
	return strings.ToLower(strings.TrimSpace(client)) + "|" + strings.TrimSpace(process)
}

func normalizeWhatsappCatalogClient(client string) string {
	client = strings.TrimSpace(client)
	if client == "" {
		return defaultWhatsappClient
	}
	return client
}

// FetchActiveWhatsappTemplatesForProcess returns active WHATSAPP TemplateDetails rows
// for Process+Client, ordered by Id ASC. Results are cached briefly in-process.
//
// Deprecated for csvfallback publish: use pkg/cache.ListActiveWhatsappTemplates
// (startup/update TemplateDetails snapshot). Kept for optional SQL-backed callers/tests.
func FetchActiveWhatsappTemplatesForProcess(ctx context.Context, process, client string) ([]WhatsappTemplateCatalogRow, error) {
	process = strings.TrimSpace(process)
	if process == "" {
		return nil, fmt.Errorf("process is required for whatsapp template catalog")
	}

	client = normalizeWhatsappCatalogClient(client)
	key := whatsappTemplateCatalogCacheKey(client, process)

	whatsappTemplateCatalogMu.Lock()
	if entry, ok := whatsappTemplateCatalogCache[key]; ok && time.Now().Before(entry.expiresAt) {
		rows := append([]WhatsappTemplateCatalogRow(nil), entry.rows...)
		whatsappTemplateCatalogMu.Unlock()
		return rows, nil
	}
	whatsappTemplateCatalogMu.Unlock()

	whatsappTemplateCatalogMu.Lock()
	tableName := whatsappTemplateDetailsTableName
	whatsappTemplateCatalogMu.Unlock()

	rows, err := whatsappTemplateCatalogFetch(ctx, DBtechWrite, tableName, process, client)
	if err != nil && DBtechRead != nil {
		rows, err = whatsappTemplateCatalogFetch(ctx, DBtechRead, tableName, process, client)
	}
	if err != nil {
		return nil, err
	}

	whatsappTemplateCatalogMu.Lock()
	whatsappTemplateCatalogCache[key] = whatsappTemplateCatalogCacheEntry{
		rows:      append([]WhatsappTemplateCatalogRow(nil), rows...),
		expiresAt: time.Now().Add(whatsappTemplateCatalogTTL),
	}
	whatsappTemplateCatalogMu.Unlock()

	return rows, nil
}

func fetchWhatsappTemplateCatalogFromDB(
	ctx context.Context,
	db *gorm.DB,
	tableName, process, client string,
) ([]WhatsappTemplateCatalogRow, error) {
	if db == nil {
		return nil, fmt.Errorf("communication database is not initialized")
	}
	tableName = strings.TrimSpace(tableName)
	if tableName == "" {
		tableName = defaultTemplateDetailsTable
	}

	query := fmt.Sprintf(`
SELECT Id, TemplateName, Vendor, AppId, Link
FROM %s
WHERE Channel = ?
  AND Process = ?
  AND Client = ?
  AND IsActive = 1
  AND TemplateName IS NOT NULL
  AND TemplateName <> ''
ORDER BY Id ASC`, tableName)

	var rows []WhatsappTemplateCatalogRow
	if err := db.WithContext(ctx).Raw(query, whatsappChannel, process, client).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("fetch whatsapp template catalog: %w", err)
	}
	return rows, nil
}

// ResetWhatsappTemplateCatalogCacheForTest clears the in-process catalog cache.
func ResetWhatsappTemplateCatalogCacheForTest() {
	whatsappTemplateCatalogMu.Lock()
	whatsappTemplateCatalogCache = map[string]whatsappTemplateCatalogCacheEntry{}
	whatsappTemplateCatalogMu.Unlock()
}

// SetWhatsappTemplateCatalogFetchForTest swaps the DB fetch function.
func SetWhatsappTemplateCatalogFetchForTest(
	fn func(context.Context, *gorm.DB, string, string, string) ([]WhatsappTemplateCatalogRow, error),
) func() {
	whatsappTemplateCatalogMu.Lock()
	prev := whatsappTemplateCatalogFetch
	whatsappTemplateCatalogFetch = fn
	whatsappTemplateCatalogMu.Unlock()
	return func() {
		whatsappTemplateCatalogMu.Lock()
		whatsappTemplateCatalogFetch = prev
		whatsappTemplateCatalogMu.Unlock()
	}
}
