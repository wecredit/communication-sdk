package channelHelper

import (
	"sort"
	"strings"

	extapimodels "github.com/wecredit/communication-sdk/internal/models/extApiModels"
	"github.com/wecredit/communication-sdk/pkg/cache"
	"github.com/wecredit/communication-sdk/sdk/variables"
)

// Inventory client names for VendorAccountsConfig.Client (hyphenated api-engine keys).
const (
	InventoryAPIEngineWeCredit = "api-engine-wecredit"
	InventoryAPIEngineTrustfin = "api-engine-trustfin"
)

// VendorAccount is one active credential row from Communication.VendorAccountsConfig.
type VendorAccount struct {
	Id           int64
	Client       string
	Channel      string
	Vendor       string
	AccountName  string
	BrandCode    string
	SenderId     string
	SenderPhone  string
	WabaId       string
	AppId        string
	ApiUrl       string
	ApiKey       string
	Username     string
	Password     string
	DltEntityId  string
	VendorConfig string
	Priority     int64
}

// InventoryClient maps wire Client + Source to VendorAccountsConfig.Client.
// Also used as the runtime identity for worker pools and provider RPS keys so
// api-engine traffic does not share marketing wecredit/trustfin budgets.
func InventoryClient(wireClient, source string) string {
	wire := strings.ToLower(strings.TrimSpace(wireClient))
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "apiengine" {
		switch wire {
		case variables.TrustFin, InventoryAPIEngineTrustfin:
			return InventoryAPIEngineTrustfin
		case variables.WeCredit, InventoryAPIEngineWeCredit, "":
			return InventoryAPIEngineWeCredit
		}
	}
	if wire == "" {
		return variables.WeCredit
	}
	return wire
}

// RateLimitClient is the client segment of provider RPS keys (vendor:client:channel).
func RateLimitClient(wireClient, source string) string {
	return InventoryClient(wireClient, source)
}

// IsApiEngineSource is true when Source marks api-engine traffic.
func IsApiEngineSource(source string) bool {
	return strings.EqualFold(strings.TrimSpace(source), "apiengine")
}

// IsWeCreditFamily is true for marketing wecredit or api-engine-wecredit (named SMS templates).
func IsWeCreditFamily(client string) bool {
	c := strings.ToLower(strings.TrimSpace(client))
	return c == variables.WeCredit || c == InventoryAPIEngineWeCredit
}

// IsTrustfinFamily reports whether a request must use a TrustFin-owned inventory account.
func IsTrustfinFamily(client string) bool {
	c := strings.ToLower(strings.TrimSpace(client))
	return c == variables.TrustFin || c == InventoryAPIEngineTrustfin
}

// SelectVendorAccount picks one active+healthy inventory row for Client×Channel×Vendor.
// v1: lowest Priority then lowest Id. No ProcessAllowlist / rotation yet.
func SelectVendorAccount(inventoryClient, channel, vendor string) (VendorAccount, bool) {
	inventoryClient = strings.ToLower(strings.TrimSpace(inventoryClient))
	channel = strings.ToUpper(strings.TrimSpace(channel))
	vendor = strings.ToUpper(strings.TrimSpace(vendor))
	if inventoryClient == "" || channel == "" || vendor == "" {
		return VendorAccount{}, false
	}

	c := cache.GetCache()
	if c == nil {
		return VendorAccount{}, false
	}
	rows, found := c.GetVendorAccounts()
	if !found || len(rows) == 0 {
		return VendorAccount{}, false
	}

	candidates := make([]VendorAccount, 0)
	for _, row := range rows {
		if row.IsActive != 1 {
			continue
		}
		if !vendorAccountHealthy(row.HealthStatus) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(row.Client), inventoryClient) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(row.Channel), channel) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(row.Vendor), vendor) {
			continue
		}
		if strings.TrimSpace(row.Client) == "" || strings.TrimSpace(row.Channel) == "" || strings.TrimSpace(row.Vendor) == "" {
			continue
		}
		candidates = append(candidates, VendorAccount{
			Id:           row.Id,
			Client:       strings.TrimSpace(row.Client),
			Channel:      strings.TrimSpace(row.Channel),
			Vendor:       strings.TrimSpace(row.Vendor),
			AccountName:  strings.TrimSpace(row.AccountName),
			BrandCode:    strings.TrimSpace(row.BrandCode),
			SenderId:     strings.TrimSpace(row.SenderId),
			SenderPhone:  strings.TrimSpace(row.SenderPhone),
			WabaId:       strings.TrimSpace(row.WabaId),
			AppId:        strings.TrimSpace(row.AppId),
			ApiUrl:       strings.TrimSpace(row.ApiUrl),
			ApiKey:       strings.TrimSpace(row.ApiKey),
			Username:     strings.TrimSpace(row.Username),
			Password:     strings.TrimSpace(row.Password),
			DltEntityId:  strings.TrimSpace(row.DltEntityId),
			VendorConfig: strings.TrimSpace(row.VendorConfig),
			Priority:     row.Priority,
		})
	}
	if len(candidates) == 0 {
		return VendorAccount{}, false
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Priority != candidates[j].Priority {
			return candidates[i].Priority < candidates[j].Priority
		}
		return candidates[i].Id < candidates[j].Id
	})
	return candidates[0], true
}

// ApplyVendorAccountToSmsRequest overlays inventory credentials onto the SMS request.
// Sets AccountResolved so Hit* refuses ENV credential splice for this attempt.
func ApplyVendorAccountToSmsRequest(req *extapimodels.SmsRequestBody, acct VendorAccount) {
	if req == nil {
		return
	}
	req.AccountResolved = true
	req.AccountName = strings.TrimSpace(acct.AccountName)
	req.AccountApiUrl = strings.TrimSpace(acct.ApiUrl)
	req.AccountApiKey = strings.TrimSpace(acct.ApiKey)
	req.AccountUsername = strings.TrimSpace(acct.Username)
	req.AccountPassword = strings.TrimSpace(acct.Password)
	req.AccountDltEntityId = strings.TrimSpace(acct.DltEntityId)
	req.AccountSenderId = strings.TrimSpace(acct.SenderId)
	req.AccountAppId = strings.TrimSpace(acct.AppId)

	if strings.TrimSpace(req.TemplateHeader) == "" && req.AccountSenderId != "" {
		req.TemplateHeader = req.AccountSenderId
	}
	if strings.TrimSpace(req.TemplateEntityId) == "" && req.AccountDltEntityId != "" {
		req.TemplateEntityId = req.AccountDltEntityId
	}
}

// ResolveSmsVendorAccount looks up inventory for wire Client+Source+Vendor and applies it.
func ResolveSmsVendorAccount(wireClient, source, channel, vendor string, req *extapimodels.SmsRequestBody) (VendorAccount, bool) {
	inventory := InventoryClient(wireClient, source)
	acct, ok := SelectVendorAccount(inventory, channel, vendor)
	if !ok {
		return VendorAccount{}, false
	}
	ApplyVendorAccountToSmsRequest(req, acct)
	return acct, true
}

func vendorAccountHealthy(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "healthy", "ok", "active", "1":
		return true
	default:
		return false
	}
}
