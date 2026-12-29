package templateCategorySync

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"github.com/wecredit/communication-sdk/sdk/variables"
	"gorm.io/gorm"
)

const (
	categorySyncUpdatedBy = "template-category-sync"
	categorySyncClient    = "wecredit"
)

// Batch failure policy: log + metric, one chunk retry, split-in-half retry, then per-name
// applyCategoryUpdate (time.Now() for CategoryUpdatedOn). Split still applies both halves;
// leaf failures are joined and returned so the cron is not marked fully successful.

// flushCategoryUpdates applies batched UPDATEs for all pending names for one vendor.
func flushCategoryUpdates(db *gorm.DB, vendor, appID string, pending map[string]TemplateCategoryRow, syncRunAt time.Time) (int, error) {
	if len(pending) == 0 {
		return 0, nil
	}

	groupKeys := GroupPendingByPayload(pending, syncRunAt)
	keys := make([]string, 0, len(groupKeys))
	for k := range groupKeys {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	var total int
	for _, key := range keys {
		names := groupKeys[key]
		if len(names) == 0 {
			continue
		}

		sample := pending[names[0]]
		computed := ComputeCategoryUpdate(sample.Name, sample.Category, sample.Status)
		n, err := applyNamesInBatches(db, vendor, appID, names, computed, syncRunAt, pending)
		total += n
		if err != nil {
			return total, err
		}
	}

	return total, nil
}

func applyNamesInBatches(db *gorm.DB, vendor, appID string, names []string, computed ApplyCategoryUpdateResult, syncRunAt time.Time, pending map[string]TemplateCategoryRow) (int, error) {
	var total int
	for _, chunk := range ChunkStrings(names, categorySyncBatchSize) {
		n, err := applyChunkWithFailurePolicy(db, vendor, appID, chunk, computed, syncRunAt, pending)
		total += n
		if err != nil {
			return total, err
		}
	}

	return total, nil
}

// applyChunkWithFailurePolicy: retry batch once, split halves on repeat failure, per-name fallback uses time.Now().
func applyChunkWithFailurePolicy(db *gorm.DB, vendor, appID string, names []string, computed ApplyCategoryUpdateResult, syncRunAt time.Time, pending map[string]TemplateCategoryRow) (int, error) {
	if len(names) == 0 {
		return 0, nil
	}

	n, err := applyBatchCategoryUpdate(db, vendor, appID, names, computed, syncRunAt)
	if err == nil {
		return n, nil
	}

	utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_batch_failed_total vendor=%s chunk_size=%d: %v", vendor, len(names), err))

	n, err = applyBatchCategoryUpdate(db, vendor, appID, names, computed, syncRunAt)
	if err == nil {
		return n, nil
	}
	utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_batch_failed_total vendor=%s chunk_size=%d retry: %v", vendor, len(names), err))

	if len(names) == 1 {
		row := pending[names[0]]
		return applyCategoryUpdate(db, vendor, appID, row.Name, row.Category, row.Status)
	}

	// Still apply both halves (partial progress); surface any leaf failures to the cron.
	mid := len(names) / 2
	n1, err1 := applyChunkWithFailurePolicy(db, vendor, appID, names[:mid], computed, syncRunAt, pending)
	n2, err2 := applyChunkWithFailurePolicy(db, vendor, appID, names[mid:], computed, syncRunAt, pending)
	return n1 + n2, errors.Join(err1, err2)
}

func applyBatchCategoryUpdate(db *gorm.DB, vendor, appID string, names []string, computed ApplyCategoryUpdateResult, syncRunAt time.Time) (int, error) {
	var touchedAt *time.Time
	if computed.TouchCategoryOn {
		t := syncRunAt
		touchedAt = &t
	}

	updates := CategoryUpdatesMap(computed, touchedAt)
	changedSQL, changedArgs := CategoryChangedPredicate(computed)
	var affected int64
	err := db.Transaction(func(tx *gorm.DB) error {
		base := templateAccountQuery(tx, vendor, appID, names)
		if strings.EqualFold(computed.ProviderCategory, "MARKETING") {
			n, err := deactivateMarketingTransitions(base.Session(&gorm.Session{}), computed, touchedAt)
			if err != nil {
				return err
			}
			affected += n
		}
		if templateHealthEnabled() && computed.CanRestoreUtility() {
			// Use the marker rather than the stored category so a template can recover
			// after reporting UTILITY with a non-approved status on an earlier run.
			recovery := CategoryUpdatesMap(computed, touchedAt)
			recovery["IsActive"] = true
			recovery["CategorySyncDeactivatedOn"] = nil
			result := base.Session(&gorm.Session{}).
				Where("IsActive = 0 AND CategorySyncDeactivatedOn IS NOT NULL").Updates(recovery)
			if result.Error != nil {
				return result.Error
			}
			affected += result.RowsAffected
		}
		res := base.Where(changedSQL, changedArgs...).Updates(updates)
		affected += res.RowsAffected
		return res.Error
	})
	if err != nil {
		return 0, err
	}
	return int(affected), nil
}

func templateAccountQuery(db *gorm.DB, vendor, appID string, names []string) *gorm.DB {
	// App IDs can be credentials. Match the provider's case-sensitive identity
	// even when the TemplateDetails collation is case-insensitive.
	return db.Table(config.Configs.TemplateDetailsTable).
		Where("Client = ? AND Channel = ? AND Vendor = ? AND TemplateName IN ?", categorySyncClient, variables.WhatsApp, vendor, names).
		Where("CAST(TRIM(AppId) AS BINARY) = CAST(? AS BINARY)", appID)
}

func deactivateMarketingTransitions(base *gorm.DB, computed ApplyCategoryUpdateResult, touchedAt *time.Time) (int64, error) {
	transition := base.Where("IsActive = 1")
	if !computed.TouchCategoryOn {
		transition = transition.Where("ProviderTemplateCategory = ?", "UTILITY")
	}
	values := CategoryUpdatesMap(computed, touchedAt)
	values["IsActive"] = false
	if templateHealthEnabled() {
		values["CategorySyncDeactivatedOn"] = time.Now().UTC().Truncate(time.Millisecond)
	}
	result := transition.Updates(values)
	return result.RowsAffected, result.Error
}

// CategoryUpdatesMap builds the TemplateDetails UPDATE for one sync payload.
// An approved provider status leaves IsActive alone in the general update.
// Utility recovery uses a separate update scoped to rows deactivated by the sync.
func CategoryUpdatesMap(computed ApplyCategoryUpdateResult, categoryUpdatedOn *time.Time) map[string]interface{} {
	updatedOn := time.Now()
	if categoryUpdatedOn != nil {
		updatedOn = *categoryUpdatedOn
	}

	updates := map[string]interface{}{
		"ProviderTemplateCategory": computed.ProviderCategory,
		"Error":                    computed.Error,
		"UpdatedOn":                updatedOn,
		"UpdatedBy":                categorySyncUpdatedBy,
	}

	if !computed.IsActive {
		updates["IsActive"] = false
		if templateHealthEnabled() && strings.EqualFold(computed.ProviderCategory, "UTILITY") {
			markSyncDeactivation(updates)
		}
	}

	if computed.TouchCategoryOn {
		updates["CategoryUpdatedOn"] = categoryUpdatedOn
	} else {
		updates["CategoryUpdatedOn"] = nil
	}

	return updates
}

func markSyncDeactivation(updates map[string]interface{}) {
	// GORM sorts assignments by column, so MySQL evaluates this before setting IsActive to 0.
	updates["CategorySyncDeactivatedOn"] = gorm.Expr("CASE WHEN IsActive = 1 THEN ? ELSE CategorySyncDeactivatedOn END", time.Now().UTC().Truncate(time.Millisecond))
}

// CategoryChangedPredicate limits the UPDATE to rows whose synced values differ,
// so unchanged templates keep their UpdatedOn/UpdatedBy and CategoryUpdatedOn.
// Uses MySQL null-safe <=> because ProviderTemplateCategory/Error may be NULL.
func CategoryChangedPredicate(computed ApplyCategoryUpdateResult) (string, []interface{}) {
	conds := []string{"NOT (ProviderTemplateCategory <=> ?)", "NOT (Error <=> ?)"}
	args := []interface{}{computed.ProviderCategory, computed.Error}

	if !computed.IsActive {
		conds = append(conds, "IsActive <> 0")
	}
	if computed.TouchCategoryOn {
		conds = append(conds, "CategoryUpdatedOn IS NULL")
	} else {
		conds = append(conds, "CategoryUpdatedOn IS NOT NULL")
	}

	return "(" + strings.Join(conds, " OR ") + ")", args
}

func loadLocalTemplateNames(db *gorm.DB, vendor string) (map[string]map[string]struct{}, error) {
	var rows []struct {
		AppID string `gorm:"column:AppId"`
		Name  string `gorm:"column:TemplateName"`
	}
	err := db.Table(config.Configs.TemplateDetailsTable).
		Select("AppId, TemplateName").
		Where("Client = ? AND Channel = ? AND Vendor = ? AND AppId IS NOT NULL AND AppId <> '' AND TemplateName IS NOT NULL AND TemplateName <> ''", categorySyncClient, variables.WhatsApp, vendor).
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("load %s WhatsApp template accounts: %w", vendor, err)
	}

	out := make(map[string]map[string]struct{})
	for _, row := range rows {
		appID := strings.TrimSpace(row.AppID)
		name := strings.TrimSpace(row.Name)
		if appID == "" || name == "" {
			continue
		}
		if out[appID] == nil {
			out[appID] = make(map[string]struct{})
		}
		out[appID][name] = struct{}{}
	}
	return out, nil
}
