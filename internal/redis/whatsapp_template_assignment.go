package redis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// WhatsappTemplateAssignmentTTL is 24h: reclaim default is 180m, so sticky keys must
// outlive reclaim + SQS/send lag and same-day overnight stuck rows. 6h is tight across
// a closed dispatch window; 48h roughly doubles Redis key retention. Tune only after
// ElastiCache memory gut-check for wa:tmpl:assigned:* volume.
const WhatsappTemplateAssignmentTTL = 24 * time.Hour

// WhatsappTemplateAssignment is the sticky blank-field resolution cached in Redis.
// Always the full resolved tuple — never cache intermediate AppId alone.
type WhatsappTemplateAssignment struct {
	TemplateName string `json:"templateName"`
	Vendor       string `json:"vendor"`
	AppId        string `json:"appId"`
}

// WhatsappTemplateCatalogEntry is the minimal catalog shape needed for round-robin.
type WhatsappTemplateCatalogEntry struct {
	TemplateName string
	Vendor       string
	AppId        string
	Link         string
}

// whatsappTemplateKV is the small Redis surface used for template assignment.
// Production uses RDB; tests inject an in-memory fake (no extra Redis test deps).
type whatsappTemplateKV interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key, value string, ttl time.Duration) error
	Incr(ctx context.Context, key string) (int64, error)
}

type goRedisWhatsappTemplateKV struct{}

func (goRedisWhatsappTemplateKV) Get(ctx context.Context, key string) (string, error) {
	if RDB == nil {
		return "", fmt.Errorf("redis client not initialized")
	}
	raw, err := RDB.Get(ctx, key).Result()
	if err == goredis.Nil {
		return "", ErrWhatsappTemplateAssignmentMiss
	}
	return raw, err
}

func (goRedisWhatsappTemplateKV) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	if RDB == nil {
		return fmt.Errorf("redis client not initialized")
	}
	return RDB.Set(ctx, key, value, ttl).Err()
}

func (goRedisWhatsappTemplateKV) Incr(ctx context.Context, key string) (int64, error) {
	if RDB == nil {
		return 0, fmt.Errorf("redis client not initialized")
	}
	return RDB.Incr(ctx, key).Result()
}

var (
	// ErrWhatsappTemplateAssignmentMiss is returned by KV.Get when the key is absent.
	ErrWhatsappTemplateAssignmentMiss                    = fmt.Errorf("whatsapp template assignment miss")
	whatsappTemplateStore             whatsappTemplateKV = goRedisWhatsappTemplateKV{}
)

// SetWhatsappTemplateKVForTest swaps the Redis store used by assignment helpers.
func SetWhatsappTemplateKVForTest(store whatsappTemplateKV) func() {
	prev := whatsappTemplateStore
	whatsappTemplateStore = store
	return func() { whatsappTemplateStore = prev }
}

// whatsappTemplateAssignedKey namespaces sticky assignments so marketing Id and
// csvfallback line numbers never collide. Counters stay process-scoped (shared).
// source examples: "marketing", "csvfallback". stickyID examples: "42", "job/42".
func whatsappTemplateAssignedKey(client, process, source, stickyID string) string {
	source = strings.TrimSpace(source)
	if source == "" {
		source = "csvfallback"
	}
	return fmt.Sprintf("wa:tmpl:assigned:%s:%s:%s:%s",
		strings.ToLower(strings.TrimSpace(client)),
		strings.TrimSpace(process),
		source,
		strings.TrimSpace(stickyID),
	)
}

// Counter key families (three scopes; "neither" reuses process+appId after picking AppId).
// When the input vendor is set, it is the first extra segment so each vendor rotates
// only inside its own templates. Non-blank input Link adds :link:{fingerprint} so
// day-specific CTA cohorts do not share rotation with other links:
//
//	wa:tmpl:counter:{client}:{process}[:{vendor}][:link:{fp}]                         — distinct AppIds
//	wa:tmpl:counter:{client}:{process}[:{vendor}][:link:{fp}]:{appId}                 — TemplateNames within AppId
//	wa:tmpl:counter:{client}:{process}[:{vendor}][:link:{fp}]:{templateName}          — AppIds within TemplateName
func whatsappTemplateCounterKey(client, process string, parts ...string) string {
	key := fmt.Sprintf("wa:tmpl:counter:%s:%s",
		strings.ToLower(strings.TrimSpace(client)),
		strings.TrimSpace(process),
	)
	for _, part := range parts {
		key += ":" + strings.TrimSpace(part)
	}
	return key
}

// whatsappTemplateLinkFingerprint returns a short stable hash of trimmed Link, or "" when blank.
func whatsappTemplateLinkFingerprint(link string) string {
	link = strings.TrimSpace(link)
	if link == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(link))
	return hex.EncodeToString(sum[:8])
}

// whatsappTemplateCounterKeyForVendor scopes rotation to the input vendor and optional Link cohort.
// Empty vendor and blank linkFingerprint keep the legacy process/appId/templateName keys.
func whatsappTemplateCounterKeyForVendor(client, process, vendor, linkFingerprint string, parts ...string) string {
	vendor = strings.ToLower(strings.TrimSpace(vendor))
	linkFingerprint = strings.TrimSpace(linkFingerprint)
	extra := make([]string, 0, len(parts)+3)
	if vendor != "" {
		extra = append(extra, vendor)
	}

	if linkFingerprint != "" {
		extra = append(extra, "link", linkFingerprint)
	}

	extra = append(extra, parts...)
	return whatsappTemplateCounterKey(client, process, extra...)
}

func whatsappAssignmentVendorMatches(assignedVendor, inputVendor string) bool {
	inputVendor = strings.TrimSpace(inputVendor)
	if inputVendor == "" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(assignedVendor), inputVendor)
}

// whatsappStickyMatchesInputs rejects a sticky hit when non-blank inputs no longer match
// the cached tuple, or when that tuple is no longer in the active catalog (deactivated
// mid-run / reused sticky id after template/AppId/link change).
func whatsappStickyMatchesInputs(
	existing *WhatsappTemplateAssignment,
	inputTemplateName, inputAppId, inputLink string,
	catalog []WhatsappTemplateCatalogEntry,
) bool {
	if existing == nil {
		return false
	}
	if inputTemplateName != "" &&
		!strings.EqualFold(strings.TrimSpace(existing.TemplateName), inputTemplateName) {
		return false
	}
	if inputAppId != "" &&
		!strings.EqualFold(strings.TrimSpace(existing.AppId), inputAppId) {
		return false
	}
	for _, row := range catalog {
		if !strings.EqualFold(strings.TrimSpace(row.TemplateName), strings.TrimSpace(existing.TemplateName)) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(row.AppId), strings.TrimSpace(existing.AppId)) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(row.Vendor), strings.TrimSpace(existing.Vendor)) {
			continue
		}
		if inputLink == "" || strings.TrimSpace(row.Link) == inputLink {
			return true
		}
	}
	return false
}

// WhatsappTemplateRoundRobinIndex maps a 1-based INCR counter onto [0, activeCount).
func WhatsappTemplateRoundRobinIndex(counterValue int64, activeCount int) (int, error) {
	if activeCount < 1 {
		return 0, fmt.Errorf("active whatsapp template count must be positive")
	}

	if counterValue < 1 {
		return 0, fmt.Errorf("whatsapp template counter value must be positive")
	}
	return int((counterValue - 1) % int64(activeCount)), nil
}

// GetWhatsappTemplateAssignment returns a prior sticky assignment, or (nil, nil) on miss.
func GetWhatsappTemplateAssignment(ctx context.Context, client, process, source, stickyID string) (*WhatsappTemplateAssignment, error) {
	key := whatsappTemplateAssignedKey(client, process, source, stickyID)
	raw, err := whatsappTemplateStore.Get(ctx, key)
	if err == ErrWhatsappTemplateAssignmentMiss {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("redis get whatsapp template assignment: %w", err)
	}

	var assigned WhatsappTemplateAssignment
	if err := json.Unmarshal([]byte(raw), &assigned); err != nil {
		return nil, fmt.Errorf("decode whatsapp template assignment: %w", err)
	}
	if strings.TrimSpace(assigned.TemplateName) == "" {
		return nil, fmt.Errorf("whatsapp template assignment missing templateName")
	}
	return &assigned, nil
}

func setWhatsappTemplateAssignment(
	ctx context.Context,
	client, process, source, stickyID string,
	assigned *WhatsappTemplateAssignment,
) error {
	payload, err := json.Marshal(assigned)
	if err != nil {
		return fmt.Errorf("encode whatsapp template assignment: %w", err)
	}
	key := whatsappTemplateAssignedKey(client, process, source, stickyID)
	if err := whatsappTemplateStore.Set(ctx, key, string(payload), WhatsappTemplateAssignmentTTL); err != nil {
		return fmt.Errorf("redis set whatsapp template assignment: %w", err)
	}
	return nil
}

// whatsappCounterIncr advances a named RR counter (Redis or process-local).
type whatsappCounterIncr func(ctx context.Context, key string) (int64, error)

func redisWhatsappCounterIncr(ctx context.Context, key string) (int64, error) {
	counter, err := whatsappTemplateStore.Incr(ctx, key)
	if err != nil {
		return 0, fmt.Errorf("redis incr whatsapp template counter: %w", err)
	}
	return counter, nil
}

func pickCatalogIndex(ctx context.Context, incr whatsappCounterIncr, counterKey string, count int) (int, error) {
	if incr == nil {
		incr = redisWhatsappCounterIncr
	}
	counter, err := incr(ctx, counterKey)
	if err != nil {
		return 0, err
	}
	return WhatsappTemplateRoundRobinIndex(counter, count)
}

// LocalWhatsappTemplateCounters is process-local RR state for csvfallback publish.
// It mirrors Redis counter key families without sticky GET/SET or network RTT.
type LocalWhatsappTemplateCounters struct {
	mu       sync.Mutex
	counters map[string]int64
}

// Incr advances key by 1 and returns the new 1-based value (same as Redis INCR).
func (c *LocalWhatsappTemplateCounters) Incr(_ context.Context, key string) (int64, error) {
	if c == nil {
		return 0, fmt.Errorf("local whatsapp template counters is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counters == nil {
		c.counters = map[string]int64{}
	}
	c.counters[key]++
	return c.counters[key], nil
}

func filterCatalogByVendor(catalog []WhatsappTemplateCatalogEntry, vendor string) []WhatsappTemplateCatalogEntry {
	want := strings.TrimSpace(vendor)
	if want == "" {
		return catalog
	}
	out := make([]WhatsappTemplateCatalogEntry, 0, len(catalog))
	for _, row := range catalog {
		if strings.EqualFold(strings.TrimSpace(row.Vendor), want) {
			out = append(out, row)
		}
	}
	return out
}

func filterCatalogByLink(catalog []WhatsappTemplateCatalogEntry, link string) []WhatsappTemplateCatalogEntry {
	want := strings.TrimSpace(link)
	if want == "" {
		return catalog
	}

	out := make([]WhatsappTemplateCatalogEntry, 0, len(catalog))
	for _, row := range catalog {
		if strings.TrimSpace(row.Link) == want {
			out = append(out, row)
		}
	}

	return out
}

func filterCatalogByAppId(catalog []WhatsappTemplateCatalogEntry, appID string) []WhatsappTemplateCatalogEntry {
	want := strings.TrimSpace(appID)
	out := make([]WhatsappTemplateCatalogEntry, 0, len(catalog))
	for _, row := range catalog {
		if strings.EqualFold(strings.TrimSpace(row.AppId), want) {
			out = append(out, row)
		}
	}
	return out
}

func filterCatalogByTemplateName(catalog []WhatsappTemplateCatalogEntry, templateName string) []WhatsappTemplateCatalogEntry {
	want := strings.TrimSpace(templateName)
	out := make([]WhatsappTemplateCatalogEntry, 0, len(catalog))
	for _, row := range catalog {
		if strings.EqualFold(strings.TrimSpace(row.TemplateName), want) {
			out = append(out, row)
		}
	}
	return out
}

func distinctCatalogAppIds(catalog []WhatsappTemplateCatalogEntry) []string {
	seen := make(map[string]struct{}, len(catalog))
	out := make([]string, 0)
	for _, row := range catalog {
		appID := strings.TrimSpace(row.AppId)
		if appID == "" {
			continue
		}
		key := strings.ToLower(appID)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, appID)
	}
	return out
}

// ResolveWhatsappTemplateIdentity resolves blank TemplateName and/or blank AppId.
//
// source namespaces the sticky key (e.g. "csvfallback"); counters stay shared with
// nurture under wa:tmpl:counter:{client}:{process}[...].
// stickyID is the stable row identity within that source (e.g. "{jobName}/{lineNo}").
//
// inputVendor, when set, is mandatory: the catalog, counters, and sticky tuple are
// limited to that vendor. A sticky hit for a different vendor is ignored and replaced.
//
// inputLink, when non-blank, further filters the catalog to TemplateDetails.Link exact
// match (after trim) and scopes Redis counters under :link:{fingerprint}.
//
// Sticky correctness: one assignment key stores the final {TemplateName,Vendor,AppId}
// tuple. On a vendor-matching GET hit that still matches non-blank inputs, the active
// catalog, and link when set, return immediately — never re-INCR either rotation step.
// Input changes or catalog deactivation on the same sticky id ignore the stale cache
// and re-resolve.
//
// Fairness (neither blank): equal across AppIds, then equal within AppId — not flat
// across every template. Nested TemplateName pick reuses counter family
// wa:tmpl:counter:{client}:{process}[:{vendor}][:link:{fp}]:{appId}.
func ResolveWhatsappTemplateIdentity(
	ctx context.Context,
	client, process, source, stickyID string,
	inputTemplateName, inputAppId, inputVendor, inputLink string,
	catalog []WhatsappTemplateCatalogEntry,
) (*WhatsappTemplateAssignment, error) {
	if strings.TrimSpace(stickyID) == "" {
		return nil, fmt.Errorf("whatsapp template sticky id is required")
	}

	inputVendor = strings.TrimSpace(inputVendor)
	inputLink = strings.TrimSpace(inputLink)
	inputTemplateName = strings.TrimSpace(inputTemplateName)
	inputAppId = strings.TrimSpace(inputAppId)
	if existing, err := GetWhatsappTemplateAssignment(ctx, client, process, source, stickyID); err != nil {
		return nil, err
	} else if existing != nil &&
		whatsappAssignmentVendorMatches(existing.Vendor, inputVendor) &&
		whatsappStickyMatchesInputs(existing, inputTemplateName, inputAppId, inputLink, catalog) {
		return existing, nil
	}

	assigned, err := resolveWhatsappTemplateIdentityFresh(
		ctx, client, process, inputTemplateName, inputAppId, inputVendor, inputLink, catalog, redisWhatsappCounterIncr,
	)
	if err != nil {
		return nil, err
	}
	if err := setWhatsappTemplateAssignment(ctx, client, process, source, stickyID, assigned); err != nil {
		return nil, err
	}
	return assigned, nil
}

// ResolveWhatsappTemplateIdentityLocal resolves blank TemplateName/AppId using the same
// fairness rules as Redis RR, but with process-local counters and no sticky keys.
// Used by csvfallback publish: EventId already includes job/runId/line, and the SQS
// payload trusts the resolved identity (TrustPayloadWhatsappIdentity).
func ResolveWhatsappTemplateIdentityLocal(
	ctx context.Context,
	client, process string,
	inputTemplateName, inputAppId, inputVendor, inputLink string,
	catalog []WhatsappTemplateCatalogEntry,
	counters *LocalWhatsappTemplateCounters,
) (*WhatsappTemplateAssignment, error) {
	if counters == nil {
		return nil, fmt.Errorf("local whatsapp template counters is required")
	}
	return resolveWhatsappTemplateIdentityFresh(
		ctx, client, process,
		strings.TrimSpace(inputTemplateName),
		strings.TrimSpace(inputAppId),
		strings.TrimSpace(inputVendor),
		strings.TrimSpace(inputLink),
		catalog,
		counters.Incr,
	)
}

func resolveWhatsappTemplateIdentityFresh(
	ctx context.Context,
	client, process string,
	inputTemplateName, inputAppId, inputVendor, inputLink string,
	catalog []WhatsappTemplateCatalogEntry,
	incr whatsappCounterIncr,
) (*WhatsappTemplateAssignment, error) {
	if len(catalog) == 0 {
		return nil, fmt.Errorf("no active whatsapp templates for process %s", process)
	}

	catalog = filterCatalogByVendor(catalog, inputVendor)
	if len(catalog) == 0 {
		return nil, fmt.Errorf("no active whatsapp templates for process %s vendor %s", process, inputVendor)
	}

	catalog = filterCatalogByLink(catalog, inputLink)
	if len(catalog) == 0 {
		if inputLink == "" {
			return nil, fmt.Errorf("no active whatsapp templates for process %s vendor %s", process, inputVendor)
		}
		return nil, fmt.Errorf("no active whatsapp templates for process %s vendor %s link %s", process, inputVendor, inputLink)
	}

	linkFP := whatsappTemplateLinkFingerprint(inputLink)
	templateName := strings.TrimSpace(inputTemplateName)
	appID := strings.TrimSpace(inputAppId)

	var assigned *WhatsappTemplateAssignment
	var err error
	switch {
	case templateName == "" && appID == "":
		assigned, err = resolveNeitherBlank(ctx, client, process, inputVendor, linkFP, catalog, incr)
	case templateName == "" && appID != "":
		assigned, err = resolveBlankTemplateName(ctx, client, process, inputVendor, linkFP, appID, catalog, incr)
	case templateName != "" && appID == "":
		assigned, err = resolveBlankAppId(ctx, client, process, inputVendor, linkFP, templateName, catalog, incr)
	default:
		return nil, fmt.Errorf("whatsapp template resolution requires at least one blank of TemplateName or AppId")
	}
	if err != nil {
		return nil, err
	}
	if assigned == nil || strings.TrimSpace(assigned.TemplateName) == "" {
		return nil, fmt.Errorf("whatsapp template resolution produced empty TemplateName")
	}
	return assigned, nil
}

func resolveBlankTemplateName(
	ctx context.Context,
	client, process, vendor, linkFP, appID string,
	catalog []WhatsappTemplateCatalogEntry,
	incr whatsappCounterIncr,
) (*WhatsappTemplateAssignment, error) {
	filtered := filterCatalogByAppId(catalog, appID)
	if len(filtered) == 0 {
		if strings.TrimSpace(vendor) == "" {
			return nil, fmt.Errorf("no active whatsapp templates for process %s appId %s", process, appID)
		}
		return nil, fmt.Errorf("no active whatsapp templates for process %s vendor %s appId %s", process, vendor, appID)
	}
	idx, err := pickCatalogIndex(ctx, incr, whatsappTemplateCounterKeyForVendor(client, process, vendor, linkFP, appID), len(filtered))
	if err != nil {
		return nil, err
	}
	chosen := filtered[idx]
	return &WhatsappTemplateAssignment{
		TemplateName: strings.TrimSpace(chosen.TemplateName),
		Vendor:       strings.TrimSpace(chosen.Vendor),
		AppId:        strings.TrimSpace(chosen.AppId),
	}, nil
}

func resolveBlankAppId(
	ctx context.Context,
	client, process, vendor, linkFP, templateName string,
	catalog []WhatsappTemplateCatalogEntry,
	incr whatsappCounterIncr,
) (*WhatsappTemplateAssignment, error) {
	filtered := filterCatalogByTemplateName(catalog, templateName)
	if len(filtered) == 0 {
		if strings.TrimSpace(vendor) == "" {
			return nil, fmt.Errorf("no active whatsapp templates for process %s template %s", process, templateName)
		}
		return nil, fmt.Errorf("no active whatsapp templates for process %s vendor %s template %s", process, vendor, templateName)
	}
	idx, err := pickCatalogIndex(ctx, incr, whatsappTemplateCounterKeyForVendor(client, process, vendor, linkFP, templateName), len(filtered))
	if err != nil {
		return nil, err
	}
	chosen := filtered[idx]
	return &WhatsappTemplateAssignment{
		TemplateName: strings.TrimSpace(chosen.TemplateName),
		Vendor:       strings.TrimSpace(chosen.Vendor),
		AppId:        strings.TrimSpace(chosen.AppId),
	}, nil
}

func resolveNeitherBlank(
	ctx context.Context,
	client, process, vendor, linkFP string,
	catalog []WhatsappTemplateCatalogEntry,
	incr whatsappCounterIncr,
) (*WhatsappTemplateAssignment, error) {
	appIDs := distinctCatalogAppIds(catalog)
	if len(appIDs) == 0 {
		// No non-empty AppIds: fall back to flat TemplateName RR on process counter
		// (legacy blank-TemplateName behavior when catalog AppIds are missing).
		idx, err := pickCatalogIndex(ctx, incr, whatsappTemplateCounterKeyForVendor(client, process, vendor, linkFP), len(catalog))
		if err != nil {
			return nil, err
		}
		chosen := catalog[idx]
		return &WhatsappTemplateAssignment{
			TemplateName: strings.TrimSpace(chosen.TemplateName),
			Vendor:       strings.TrimSpace(chosen.Vendor),
			AppId:        strings.TrimSpace(chosen.AppId),
		}, nil
	}

	appIdx, err := pickCatalogIndex(ctx, incr, whatsappTemplateCounterKeyForVendor(client, process, vendor, linkFP), len(appIDs))
	if err != nil {
		return nil, err
	}
	chosenAppID := appIDs[appIdx]
	return resolveBlankTemplateName(ctx, client, process, vendor, linkFP, chosenAppID, catalog, incr)
}
