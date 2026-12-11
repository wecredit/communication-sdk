package cache

import (
	"fmt"
	"strings"

	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/sdk/models"
	"github.com/wecredit/communication-sdk/sdk/utils"
	"gorm.io/gorm"
)

// VendorAccountRow is a typed Communication.VendorAccountsConfig scan target.
type VendorAccountRow struct {
	Id           int64  `gorm:"column:Id"`
	Client       string `gorm:"column:Client"`
	Channel      string `gorm:"column:Channel"`
	Vendor       string `gorm:"column:Vendor"`
	AccountName  string `gorm:"column:AccountName"`
	BrandCode    string `gorm:"column:BrandCode"`
	SenderId     string `gorm:"column:SenderId"`
	SenderPhone  string `gorm:"column:SenderPhone"`
	WabaId       string `gorm:"column:WabaId"`
	AppId        string `gorm:"column:AppId"`
	ApiUrl       string `gorm:"column:ApiUrl"`
	ApiKey       string `gorm:"column:ApiKey"`
	Username     string `gorm:"column:Username"`
	Password     string `gorm:"column:Password"`
	DltEntityId  string `gorm:"column:DltEntityId"`
	VendorConfig string `gorm:"column:VendorConfig"`
	Priority     int64  `gorm:"column:Priority"`
	HealthStatus string `gorm:"column:HealthStatus"`
	IsActive     int    `gorm:"column:IsActive"`
}

func LoadConsumerDataIntoCache(config models.Config) {
	// Initializing Cache Items
	utils.Info("Initializing Ristretto cache...")

	// Initialize the global cache
	InitializeCache()

	// Store auth data into cache
	storeDataIntoCache(AuthDetails, config.BasicAuthTableName, database.DBtechRead)

	// Store Vendors Data into cache
	StoreMappedDataIntoCache(VendorsData, config.VendorTable, "Name", "Channel", database.DBtechRead)

	StoreMappedDataIntoCache(ClientsData, config.ClientsTable, "Name", "Channel", database.DBtechRead)

	loadVendorAccountsIntoCache(config)

	// storeDataIntoCache(ActiveVendors, config.VendorTable, database.DBtechRead)

	// Store auth data into cache
	// StoreMappedDataIntoCache(RcsTemplateAppData, config.RcsTemplateAppIdTable, "AppId", "", database.DBtechRead)

	// Store Vendors Data into cache
	// StoreMappedDataIntoCache(RcsTemplateAppData, config.RcsTemplateAppIdTable, "AppId", "", database.DBtech)

}

// GetVendorAccounts returns typed inventory rows.
func (c *Cache) GetVendorAccounts() ([]VendorAccountRow, bool) {
	if c == nil {
		return nil, false
	}
	value, found := c.store.Get(VendorAccountsData)
	if !found {
		return nil, false
	}
	rows, ok := value.([]VendorAccountRow)
	if !ok {
		return nil, false
	}
	return rows, true
}

// loadVendorAccountsIntoCache loads Communication.VendorAccountsConfig as typed rows.
// Blank table name skips load. Failure is non-fatal — Hit* falls back to ENV credentials.
func loadVendorAccountsIntoCache(config models.Config) {
	table := strings.TrimSpace(config.VendorAccountsTable)
	if table == "" {
		utils.Info("VENDOR_ACCOUNTS_TABLE blank; skipping VendorAccountsConfig cache load")
		return
	}
	if err := storeVendorAccountsTyped(table, database.DBtechRead); err != nil {
		utils.Warn(fmt.Sprintf("VendorAccountsConfig cache load failed (ENV SMS fallback remains): %v", err))
	}
}

func storeVendorAccountsTyped(table string, db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("vendor accounts db is nil")
	}
	utils.Info(fmt.Sprintf("Initializing cache for key: %s (table: %s)", VendorAccountsData, table))

	var rows []VendorAccountRow
	if err := db.Table(table).Find(&rows).Error; err != nil {
		return fmt.Errorf("failed to fetch VendorAccountsConfig from %s: %w", table, err)
	}
	if len(rows) == 0 {
		utils.Warn(fmt.Sprintf("cache init: table %s returned 0 records (key: %s)", table, VendorAccountsData))
	}

	c := GetCache()
	if c == nil {
		return fmt.Errorf("cache not initialized")
	}
	if !c.Set(VendorAccountsData, rows) {
		return fmt.Errorf("failed to set cache for key %s", VendorAccountsData)
	}
	c.Wait()
	utils.Info(fmt.Sprintf("Cache initialized successfully for key: %s (records: %d)", VendorAccountsData, len(rows)))
	return nil
}
