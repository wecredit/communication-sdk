package apiServices

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/internal/configurationcache"
	"github.com/wecredit/communication-sdk/internal/models/apiModels"
	internalredis "github.com/wecredit/communication-sdk/internal/redis"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const likeEscapeChar = "!"

// templateListOrderClause returns the role-based default ORDER BY when sortBy is omitted.
func templateListOrderClause(unrestricted bool) string {
	if unrestricted {
		return "Client ASC, Process ASC, TemplateName ASC, Channel ASC, COALESCE(UpdatedOn, CreatedOn) DESC, Id DESC"
	}
	return "Process ASC, Channel ASC, TemplateName ASC, COALESCE(UpdatedOn, CreatedOn) DESC, Id DESC"
}

// TemplateListOrderClause is the role-based default ORDER BY when sortBy is omitted.
func TemplateListOrderClause(unrestricted bool) string {
	return templateListOrderClause(unrestricted)
}

// EscapeLikePattern escapes !, %, and _ for MySQL LIKE ... ESCAPE '!'.
func EscapeLikePattern(term string) string {
	replacer := strings.NewReplacer(
		"!", "!!",
		"%", "!%",
		"_", "!_",
	)
	return replacer.Replace(term)
}

type TemplateService struct {
	ReadDB  *gorm.DB
	WriteDB *gorm.DB
}

func NewTemplateService(readDB, writeDB *gorm.DB) *TemplateService {
	return &TemplateService{ReadDB: readDB, WriteDB: writeDB}
}

// GetTemplates gets the templates from the database
func (s *TemplateService) GetTemplates(params apiModels.TemplateListParams) (*apiModels.TemplateListResult, error) {
	orderClause, err := ResolveTemplateListOrder(params.SortBy, params.SortDir, params.Unrestricted)
	if err != nil {
		return nil, err
	}

	query := s.ReadDB.Table(config.Configs.TemplateDetailsTable)
	if params.Process != "" {
		query = query.Where("Process = ?", params.Process)
	}

	if params.Stage != "" {
		query = query.Where("Stage = CAST(? AS DECIMAL(10,2))", params.Stage)
	}

	if params.Client != "" {
		query = query.Where("Client = ?", params.Client)
	}

	if params.Channel != "" {
		query = query.Where("Channel = ?", params.Channel)
	}

	if params.Vendor != "" {
		query = query.Where("Vendor = ?", params.Vendor)
	}

	if params.Search != "" {
		like := "%" + EscapeLikePattern(params.Search) + "%"
		query = query.Where(
			"(TemplateName LIKE ? ESCAPE '"+likeEscapeChar+"' OR Process LIKE ? ESCAPE '"+likeEscapeChar+"' OR Channel LIKE ? ESCAPE '"+likeEscapeChar+"' OR Vendor LIKE ? ESCAPE '"+likeEscapeChar+"' OR Client LIKE ? ESCAPE '"+likeEscapeChar+"' OR CAST(DltTemplateId AS CHAR) LIKE ? ESCAPE '"+likeEscapeChar+"' OR VoiceId LIKE ? ESCAPE '"+likeEscapeChar+"')",
			like, like, like, like, like, like, like,
		)
	}

	var totalItems int64
	if err := query.Count(&totalItems).Error; err != nil {
		return nil, fmt.Errorf("count templates: %w", err)
	}

	templates := make([]apiModels.TemplateListItem, 0, params.PageSize)
	offset := (params.Page - 1) * params.PageSize

	if err := query.
		Select("Id, Client, Channel, Process, CAST(Stage AS CHAR) AS Stage, Vendor, TemplateName, VoiceId, DltTemplateId, AppId, ProviderTemplateCategory, Error, CategoryUpdatedOn, IsActive, CreatedOn, COALESCE(UpdatedOn, CreatedOn) AS UpdatedOn, CreatedBy, UpdatedBy").
		Order(orderClause).
		Limit(params.PageSize).
		Offset(offset).
		Find(&templates).Error; err != nil {
		return nil, fmt.Errorf("list templates: %w", err)
	}

	return &apiModels.TemplateListResult{Items: templates, TotalItems: totalItems}, nil
}

// ListDistinctProcesses returns distinct non-empty Process values, optionally scoped by client.
func (s *TemplateService) ListDistinctProcesses(client string) ([]string, error) {
	query := s.ReadDB.Table(config.Configs.TemplateDetailsTable).
		Distinct("Process").
		Where("Process <> ?", "").
		Order("Process ASC")

	if client != "" {
		query = query.Where("Client = ?", client)
	}

	processes := make([]string, 0)
	if err := query.Pluck("Process", &processes).Error; err != nil {
		return nil, fmt.Errorf("list distinct processes: %w", err)
	}

	return processes, nil
}

// GetTemplateByID gets a template by its ID
func (s *TemplateService) GetTemplateByID(id uint) (*apiModels.Templatedetails, error) {
	var template apiModels.Templatedetails

	// get the template from the database
	if err := s.ReadDB.Table(config.Configs.TemplateDetailsTable).Where("Id = ?", id).First(&template).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTemplateNotFound
		}

		return nil, fmt.Errorf("get template %d: %w", id, err)
	}

	return &template, nil
}

// AddTemplate adds a template
func (s *TemplateService) AddTemplate(template *apiModels.Templatedetails, actorUsername string) error {
	now := adminNow()
	template.CreatedOn = now
	template.UpdatedOn = &now
	template.CreatedBy = actorUsername
	template.UpdatedBy = actorUsername
	normalizeTemplate(template)
	if err := ValidateTemplateStructure(*template); err != nil {
		return fmt.Errorf("%w: %v", ErrTemplateValidation, err)
	}

	var invalidationVersion int64
	err := s.WriteDB.Connection(func(conn *gorm.DB) error {
		var lockName string
		var writeLockName string
		var stageLocks []string
		defer func() {
			releaseResolutionLock(conn, lockName)
			releaseStageConfigurationLocks(conn, stageLocks)
			releaseTemplateWriteLock(conn, writeLockName)
		}()
		var err error
		writeLockName, err = acquireTemplateWriteLock(conn)
		if err != nil {
			return err
		}

		stageIdentity, err := templateStageLockIdentity(*template)
		if err != nil {
			return fmt.Errorf("derive template stage lock: %w", err)
		}

		stageLocks, err = acquireStageConfigurationLocks(conn, stageIdentity)
		if err != nil {
			return err
		}
		lockName, err = acquireCreateResolutionLock(conn, *template)
		if err != nil {
			return err
		}

		return conn.Session(&gorm.Session{NewDB: true}).Transaction(func(tx *gorm.DB) error {
			if err := validateAndInsertTemplate(tx, template); err != nil {
				return err
			}

			if !template.IsActive {
				return nil
			}

			invalidationVersion, err = configurationcache.IncrementTemplateVersion(tx, config.Configs.ConfigurationVersionTable)
			return err
		})
	})

	if err != nil {
		return err
	}

	if invalidationVersion == 0 {
		utils.Info(fmt.Sprintf(
			"template cache reload not required (operation=create templateId=%d reason=template-is-inactive)",
			template.Id,
		))
		return nil
	}

	publishTemplateInvalidation(invalidationVersion)
	return nil
}

// UpdateTemplateById updates a template by its ID
func (s *TemplateService) UpdateTemplateById(id int, updates apiModels.TemplateUpdateRequest, actorUsername string) (*apiModels.Templatedetails, error) {
	var saved apiModels.Templatedetails
	var invalidationVersion int64
	err := s.WriteDB.Connection(func(conn *gorm.DB) error {
		var lockName string
		var mutationLockName string
		var writeLockName string
		var stageLocks []string
		defer func() {
			releaseResolutionLock(conn, lockName)
			releaseStageConfigurationLocks(conn, stageLocks)
			releaseTemplateMutationLock(conn, mutationLockName)
			releaseTemplateWriteLock(conn, writeLockName)
		}()

		var err error
		writeLockName, err = acquireTemplateWriteLock(conn)
		if err != nil {
			return err
		}
		mutationLockName, err = acquireTemplateMutationLock(conn, id)
		if err != nil {
			return err
		}

		var discovered apiModels.Templatedetails
		if err := conn.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).Where("Id = ?", id).First(&discovered).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrTemplateNotFound
			}
			return fmt.Errorf("discover template %d for update: %w", id, err)
		}

		saved = discovered
		updates.Apply(&saved)
		normalizeTemplate(&saved)
		if err := ValidateTemplateStructure(saved); err != nil {
			return fmt.Errorf("%w: %v", ErrTemplateValidation, err)
		}

		stageIdentity, err := templateStageLockIdentity(saved)
		if err != nil {
			return fmt.Errorf("derive template stage lock: %w", err)
		}

		stageLocks, err = acquireStageConfigurationLocks(conn, stageIdentity)
		if err != nil {
			return err
		}
		lockName, err = acquireResolutionLock(conn, saved)
		if err != nil {
			return err
		}

		return conn.Session(&gorm.Session{NewDB: true}).Transaction(func(tx *gorm.DB) error {
			var current apiModels.Templatedetails
			if err := tx.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).
				Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("Id = ?", id).First(&current).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrTemplateNotFound
				}
				return fmt.Errorf("lock template %d for update: %w", id, err)
			}
			if !reflect.DeepEqual(current, discovered) {
				return ErrTemplateStale
			}

			wasActive := current.IsActive
			if err := validateStagePrerequisites(tx, saved); err != nil {
				return err
			}

			now := adminNow()
			saved.UpdatedOn = &now
			saved.UpdatedBy = actorUsername
			result := tx.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).Where("Id = ?", id).
				Select(
					"Client", "Channel", "Process", "Stage", "Vendor", "TemplateName", "VoiceId",
					"ImageId", "ImageUrl", "DltTemplateId", "TemplateEntityId", "TemplateHeader",
					"IsActive", "TemplateText", "Link", "UpdatedOn", "UpdatedBy", "TemplateCategory",
					"TemplateVariables", "SmsFallbackVariables", "Subject", "FromEmail",
					"AppId", "ProviderTemplateCategory", "LanguageCode", "CampaignId", "CtaId", "WabaNumber",
				).
				Updates(&saved)
			if result.Error != nil {
				return fmt.Errorf("update template %d: %w", id, result.Error)
			}
			if result.RowsAffected != 1 {
				return ErrTemplateStale
			}
			providerIdentityChanged := current.Client != saved.Client || current.Channel != saved.Channel ||
				current.Vendor != saved.Vendor || current.AppId != saved.AppId || current.TemplateName != saved.TemplateName
			// An explicit admin status or a different provider identity supersedes the cron's deactivation.
			clearSyncDeactivation := current.CategorySyncDeactivatedOn != nil && (updates.IsActive != nil || providerIdentityChanged)
			if clearSyncDeactivation || (!wasActive && saved.IsActive && strings.EqualFold(strings.TrimSpace(config.Configs.WhatsappTemplateHealthEnabled), "true")) {
				if err := tx.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).
					Where("Id = ?", id).Update("CategorySyncDeactivatedOn", nil).Error; err != nil {
					return fmt.Errorf("update template %d clear category sync deactivation: %w", id, err)
				}
			}

			if !wasActive && !saved.IsActive {
				return nil
			}

			invalidationVersion, err = configurationcache.IncrementTemplateVersion(tx, config.Configs.ConfigurationVersionTable)
			return err
		})
	})

	if err != nil {
		return nil, err
	}

	publishTemplateInvalidation(invalidationVersion)
	return &saved, nil
}

// SetTemplatesActive atomically changes active state for the supplied templates.
func (s *TemplateService) SetTemplatesActive(ids []int, active bool, actorUsername string, allowedClients []string, unrestricted bool) error {
	if len(ids) == 0 {
		return errors.New("at least one template ID is required")
	}

	if !unrestricted && len(allowedClients) == 0 {
		return errors.New("client scope is required")
	}

	var invalidationVersion int64
	err := s.WriteDB.Connection(func(conn *gorm.DB) error {
		var writeLock string
		defer func() { releaseTemplateWriteLock(conn, writeLock) }()
		var err error
		writeLock, err = acquireTemplateWriteLock(conn)
		if err != nil {
			return err
		}

		return conn.Session(&gorm.Session{NewDB: true}).Transaction(func(tx *gorm.DB) error {
			query := tx.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).
				Clauses(clause.Locking{Strength: "UPDATE"}).Where("Id IN ?", ids)
			if !unrestricted {
				query = query.Where("Client IN ?", allowedClients)
			}
			var rows []apiModels.Templatedetails
			if err := query.Find(&rows).Error; err != nil {
				return fmt.Errorf("load templates for bulk status update: %w", err)
			}

			if len(rows) != len(ids) {
				return ErrTemplateNotFound
			}

			now := adminNow()
			activeStateChanged := false
			healthEnabled := strings.EqualFold(strings.TrimSpace(config.Configs.WhatsappTemplateHealthEnabled), "true")
			for _, row := range rows {
				if row.IsActive == active && row.CategorySyncDeactivatedOn == nil {
					continue
				}
				activeStateChanged = activeStateChanged || row.IsActive != active
				update := tx.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).Where("Id = ?", row.Id)
				if !unrestricted {
					update = update.Where("Client IN ?", allowedClients)
				}
				values := map[string]interface{}{"IsActive": active, "UpdatedOn": now, "UpdatedBy": actorUsername}
				if row.CategorySyncDeactivatedOn != nil || (active && healthEnabled) {
					values["CategorySyncDeactivatedOn"] = nil
				}
				result := update.Updates(values)
				if result.Error != nil {
					return fmt.Errorf("update template %d active state: %w", row.Id, result.Error)
				}
			}

			if !activeStateChanged {
				return nil
			}
			invalidationVersion, err = configurationcache.IncrementTemplateVersion(tx, config.Configs.ConfigurationVersionTable)
			return err
		})
	})

	if err != nil {
		return err
	}

	publishTemplateInvalidation(invalidationVersion)
	return nil
}

// DeleteTemplate deletes a template
func (s *TemplateService) DeleteTemplate(id int) error {
	var invalidationVersion int64
	err := s.WriteDB.Connection(func(conn *gorm.DB) error {
		var lockName string
		var mutationLockName string
		var writeLockName string
		defer func() {
			releaseResolutionLock(conn, lockName)
			releaseTemplateMutationLock(conn, mutationLockName)
			releaseTemplateWriteLock(conn, writeLockName)
		}()

		var err error
		writeLockName, err = acquireTemplateWriteLock(conn)
		if err != nil {
			return err
		}
		mutationLockName, err = acquireTemplateMutationLock(conn, id)
		if err != nil {
			return err
		}

		var discovered apiModels.Templatedetails
		if err := conn.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).Where("Id = ?", id).First(&discovered).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrTemplateNotFound
			}
			return fmt.Errorf("discover template %d for delete: %w", id, err)
		}

		lockName, err = acquireResolutionLock(conn, discovered)
		if err != nil {
			return err
		}

		return conn.Session(&gorm.Session{NewDB: true}).Transaction(func(tx *gorm.DB) error {
			var current apiModels.Templatedetails
			if err := tx.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).
				Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("Id = ?", id).First(&current).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrTemplateNotFound
				}
				return fmt.Errorf("lock template %d for delete: %w", id, err)
			}
			if !reflect.DeepEqual(current, discovered) {
				return ErrTemplateStale
			}

			result := tx.Session(&gorm.Session{NewDB: true}).Table(config.Configs.TemplateDetailsTable).Where("Id = ?", id).Delete(&apiModels.Templatedetails{})
			if result.Error != nil {
				return result.Error
			}

			// check if the rows affected is 0
			if result.RowsAffected == 0 {
				return ErrTemplateStale
			}

			if !current.IsActive {
				return nil
			}

			invalidationVersion, err = configurationcache.IncrementTemplateVersion(tx, config.Configs.ConfigurationVersionTable)
			return err
		})
	})

	if err != nil {
		return err
	}

	publishTemplateInvalidation(invalidationVersion)
	return nil
}

// publishTemplateInvalidation publishes a template invalidation event
func publishTemplateInvalidation(templateVersion int64) {
	if templateVersion <= 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// publish the template invalidation event
	if err := configurationcache.PublishTemplateInvalidation(ctx, internalredis.RDB, config.Configs.Environment, templateVersion); err != nil {
		// The transaction is already committed. Version polling recovers a missed event.
		utils.Error(err)
		return
	}

	utils.Info(fmt.Sprintf(
		"template cache invalidation published (environment=%s templateVersion=%d)",
		config.Configs.Environment, templateVersion,
	))
}

func (s *TemplateService) GetWhatsappTemplateHealthSummary(client, process, vendor string) ([]apiModels.WhatsappTemplateHealthSummary, error) {
	var vendorRows []struct {
		Client  string `gorm:"column:Client"`
		Process string `gorm:"column:Process"`
		apiModels.WhatsappTemplateHealthVendorSummary
	}
	query := s.ReadDB.Table(config.Configs.TemplateDetailsTable).
		Select("Client, Process, COALESCE(Vendor, '') AS Vendor, SUM(CASE WHEN IsActive = 1 THEN 1 ELSE 0 END) AS ActiveTemplates, SUM(CASE WHEN IsActive = 0 THEN 1 ELSE 0 END) AS InactiveTemplates, COUNT(*) AS TotalTemplates").
		Where("Channel = ?", "WHATSAPP")
	if client != "" {
		query = query.Where("Client = ?", client)
	}
	if process != "" {
		query = query.Where("Process = ?", process)
	}
	if vendor != "" {
		query = query.Where("Vendor = ?", strings.ToUpper(vendor))
	}
	if err := query.Group("Client, Process, COALESCE(Vendor, '')").
		Order("Client ASC, Process ASC, Vendor ASC").Scan(&vendorRows).Error; err != nil {
		return nil, fmt.Errorf("list WhatsApp template health summary: %w", err)
	}
	rows := make([]apiModels.WhatsappTemplateHealthSummary, 0)
	for _, vendorRow := range vendorRows {
		if len(rows) == 0 || rows[len(rows)-1].Client != vendorRow.Client || rows[len(rows)-1].Process != vendorRow.Process {
			rows = append(rows, apiModels.WhatsappTemplateHealthSummary{Client: vendorRow.Client, Process: vendorRow.Process})
		}
		row := &rows[len(rows)-1]
		row.ActiveTemplates += vendorRow.ActiveTemplates
		row.InactiveTemplates += vendorRow.InactiveTemplates
		row.TotalTemplates += vendorRow.TotalTemplates
		row.Vendors = append(row.Vendors, vendorRow.WhatsappTemplateHealthVendorSummary)
	}
	return rows, nil
}

func (s *TemplateService) ListWhatsappTemplateHealthTemplates(client, process, search, status, vendor string, page, pageSize int, categorySyncDeactivatedOnly bool) (*apiModels.WhatsappTemplateHealthResult, error) {
	query := s.ReadDB.Table(config.Configs.TemplateDetailsTable).
		Where("Channel = ?", "WHATSAPP")
	if client != "" {
		query = query.Where("Client = ?", client)
	}
	if process != "" {
		query = query.Where("Process = ?", process)
	}
	if vendor != "" {
		query = query.Where("Vendor = ?", strings.ToUpper(vendor))
	}
	if status == "active" {
		query = query.Where("IsActive = 1")
	} else if status == "inactive" {
		query = query.Where("IsActive = 0")
	}
	if search = strings.TrimSpace(search); search != "" {
		pattern := "%" + EscapeLikePattern(search) + "%"
		query = query.Where("(TemplateName LIKE ? ESCAPE '!' OR Process LIKE ? ESCAPE '!' OR Vendor LIKE ? ESCAPE '!' OR ProviderTemplateCategory LIKE ? ESCAPE '!')", pattern, pattern, pattern, pattern)
	}
	order := "Client ASC, Process ASC, TemplateName ASC, Vendor ASC, Id DESC"
	if categorySyncDeactivatedOnly {
		query = query.Where("IsActive = 0 AND CategorySyncDeactivatedOn IS NOT NULL")
		order = "CategorySyncDeactivatedOn DESC, Id DESC"
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, fmt.Errorf("count WhatsApp template health rows: %w", err)
	}
	var items []apiModels.WhatsappTemplateHealthItem
	err := query.Select("Id, Client, Process, Vendor, TemplateName, ProviderTemplateCategory, Error, IsActive, CategorySyncDeactivatedOn, CategoryUpdatedOn").
		Order(order).
		Offset((page - 1) * pageSize).Limit(pageSize).Scan(&items).Error
	if err != nil {
		return nil, fmt.Errorf("list WhatsApp template health rows: %w", err)
	}
	return &apiModels.WhatsappTemplateHealthResult{Items: items, TotalItems: total}, nil
}
