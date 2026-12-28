package templateCategorySync

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/database"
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
func flushCategoryUpdates(vendor string, pending map[string]TemplateCategoryRow, syncRunAt time.Time) (int, error) {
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
		n, err := applyNamesInBatches(vendor, names, computed, syncRunAt, pending)
		total += n
		if err != nil {
			return total, err
		}
	}

	return total, nil
}

func applyNamesInBatches(vendor string, names []string, computed ApplyCategoryUpdateResult, syncRunAt time.Time, pending map[string]TemplateCategoryRow) (int, error) {
	var total int
	for _, chunk := range ChunkStrings(names, categorySyncBatchSize) {
		n, err := applyChunkWithFailurePolicy(vendor, chunk, computed, syncRunAt, pending)
		total += n
		if err != nil {
			return total, err
		}
	}

	return total, nil
}

// applyChunkWithFailurePolicy: retry batch once, split halves on repeat failure, per-name fallback uses time.Now().
func applyChunkWithFailurePolicy(vendor string, names []string, computed ApplyCategoryUpdateResult, syncRunAt time.Time, pending map[string]TemplateCategoryRow) (int, error) {
	if len(names) == 0 {
		return 0, nil
	}

	n, err := applyBatchCategoryUpdate(vendor, names, computed, syncRunAt)
	if err == nil {
		return n, nil
	}

	utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_batch_failed_total vendor=%s chunk_size=%d: %v", vendor, len(names), err))

	n, err = applyBatchCategoryUpdate(vendor, names, computed, syncRunAt)
	if err == nil {
		return n, nil
	}
	utils.Error(fmt.Errorf("metric_name=whatsapp_template_sync_batch_failed_total vendor=%s chunk_size=%d retry: %v", vendor, len(names), err))

	if len(names) == 1 {
		row := pending[names[0]]
		return applyCategoryUpdate(vendor, row.Name, row.Category, row.Status)
	}

	// Still apply both halves (partial progress); surface any leaf failures to the cron.
	mid := len(names) / 2
	n1, err1 := applyChunkWithFailurePolicy(vendor, names[:mid], computed, syncRunAt, pending)
	n2, err2 := applyChunkWithFailurePolicy(vendor, names[mid:], computed, syncRunAt, pending)
	return n1 + n2, errors.Join(err1, err2)
}

func applyBatchCategoryUpdate(vendor string, names []string, computed ApplyCategoryUpdateResult, syncRunAt time.Time) (int, error) {
	var touchedAt *time.Time
	if computed.TouchCategoryOn {
		t := syncRunAt
		touchedAt = &t
	}

	updates := CategoryUpdatesMap(computed, touchedAt)
	changedSQL, changedArgs := CategoryChangedPredicate(computed)
	var affected int64
	err := database.DBtechWrite.Transaction(func(tx *gorm.DB) error {
		base := tx.Table(config.Configs.TemplateDetailsTable).
			Where("Client = ? AND Channel = ? AND Vendor = ? AND TemplateName IN ?", categorySyncClient, variables.WhatsApp, vendor, names)
		if strings.EqualFold(computed.ProviderCategory, "MARKETING") {
			// Check the stored category before the regular update overwrites it.
			transition := CategoryUpdatesMap(computed, touchedAt)
			transition["IsActive"] = false
			if templateHealthEnabled() {
				transition["CategorySyncDeactivatedOn"] = time.Now().UTC().Truncate(time.Millisecond)
			}
			result := base.Session(&gorm.Session{}).
				Where("IsActive = 1 AND ProviderTemplateCategory = ?", "UTILITY").
				Updates(transition)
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

// CategoryUpdatesMap builds the TemplateDetails UPDATE for one sync payload.
// The sync only deactivates: an APPROVED provider status leaves IsActive alone
// so templates switched off in admin are never re-enabled by the cron.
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
	}

	if computed.TouchCategoryOn {
		updates["CategoryUpdatedOn"] = categoryUpdatedOn
	} else {
		updates["CategoryUpdatedOn"] = nil
	}

	return updates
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

func loadLocalTemplateNames(vendor string) (map[string]struct{}, error) {
	var names []string
	err := database.DBtechWrite.Table(config.Configs.TemplateDetailsTable).
		Where("Client = ? AND Channel = ? AND Vendor = ? AND TemplateName IS NOT NULL AND TemplateName <> ''", categorySyncClient, variables.WhatsApp, vendor).
		Distinct("TemplateName").
		Pluck("TemplateName", &names).Error
	if err != nil {
		return nil, err
	}

	out := make(map[string]struct{}, len(names))
	for _, raw := range names {
		n := strings.TrimSpace(raw)
		if n == "" {
			continue
		}
		out[n] = struct{}{}
	}

	return out, nil
}
