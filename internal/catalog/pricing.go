package catalog

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultPricingEndpoint is the OpenRouter model catalog used for price discovery.
const DefaultPricingEndpoint = "https://openrouter.ai/api/v1/models"

// PriceEntry is a model price in USD per token.
type PriceEntry struct {
	Prompt     float64 `json:"prompt"`
	Completion float64 `json:"completion"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// PriceCatalog is the persisted and in-memory price index keyed by bare model name.
type PriceCatalog struct {
	FetchedAt time.Time             `json:"fetched_at"`
	Etag      string                `json:"etag"`
	ByModel   map[string]PriceEntry `json:"by_model"`
}

// PriceOverride is a config-provided model price in USD per million tokens.
type PriceOverride struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// EmptyPricing returns a usable price catalog with no known prices.
func EmptyPricing() *PriceCatalog {
	return &PriceCatalog{ByModel: map[string]PriceEntry{}}
}

// canonicalVendors own a model family outright. Their entry wins when a
// reseller exposes the same bare model name.
var canonicalVendors = map[string]bool{
	"openai": true, "anthropic": true, "google": true, "deepseek": true,
	"z-ai": true, "moonshotai": true, "xai": true, "mistral": true,
	"cohere": true, "meta": true, "alibaba": true, "minimax": true,
	"qwen": true, "stepfun": true, "amazon-bedrock": true, "bedrock": true,
	"zhipuai": true,
}

func vendorRank(id string) int {
	if i := strings.IndexByte(id, '/'); i > 0 && canonicalVendors[id[:i]] {
		return 0
	}
	return 1
}

func bareModelName(id string) string {
	id = strings.TrimPrefix(id, "~")
	if i := strings.IndexByte(id, '/'); i >= 0 {
		id = id[i+1:]
	}
	return id
}

func parsePrice(s string) float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return value
}

// parseOpenRouter decodes an OpenRouter pricing payload. A malformed body or
// an empty data array is an ERROR so a broken 200 never overwrites a good cache.
func parseOpenRouter(blob []byte) (*PriceCatalog, error) {
	var raw struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing struct {
				Prompt          string `json:"prompt"`
				Completion      string `json:"completion"`
				InputCacheRead  string `json:"input_cache_read"`
				InputCacheWrite string `json:"input_cache_write"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(blob, &raw); err != nil {
		return EmptyPricing(), fmt.Errorf("pricing source returned malformed JSON: %w", err)
	}
	if len(raw.Data) == 0 {
		return EmptyPricing(), fmt.Errorf("pricing source returned an empty model list")
	}

	cat := EmptyPricing()
	ranks := make(map[string]int)
	for _, model := range raw.Data {
		name := bareModelName(model.ID)
		if name == "" {
			continue
		}
		entry := PriceEntry{
			Prompt:     parsePrice(model.Pricing.Prompt),
			Completion: parsePrice(model.Pricing.Completion),
			CacheRead:  parsePrice(model.Pricing.InputCacheRead),
			CacheWrite: parsePrice(model.Pricing.InputCacheWrite),
		}
		rank := vendorRank(model.ID)
		if current, exists := ranks[name]; !exists || rank < current {
			cat.ByModel[name] = entry
			ranks[name] = rank
		}
	}
	if len(cat.ByModel) == 0 {
		return EmptyPricing(), fmt.Errorf("pricing source listed no usable models")
	}
	return cat, nil
}

// Lookup returns the exact bare-name price entry. It is nil-safe.
func (c *PriceCatalog) Lookup(model string) (PriceEntry, bool) {
	if c == nil {
		return PriceEntry{}, false
	}
	entry, ok := c.ByModel[model]
	return entry, ok
}

// ResolvePrice applies a config override before falling back to the catalog.
func ResolvePrice(overrides map[string]PriceOverride, cat *PriceCatalog, model string) (PriceEntry, bool) {
	if override, ok := overrides[model]; ok {
		return PriceEntry{
			Prompt:     override.Input / 1e6,
			Completion: override.Output / 1e6,
			CacheRead:  override.CacheRead / 1e6,
			CacheWrite: override.CacheWrite / 1e6,
		}, true
	}
	return cat.Lookup(model)
}

// PriceAliasKey indexes an Aliases map: provider + "\x00" + upstream model name.
func PriceAliasKey(provider, model string) string {
	return provider + "\x00" + model
}

// ResolveAliasedPrice prices one metered (provider, model) pair: the upstream
// model name first, then its configured routing alias. Pooled virtual provider
// ids ("name#account") look up the base provider's aliases.
func ResolveAliasedPrice(overrides map[string]PriceOverride, cat *PriceCatalog, aliases map[string]string, provider, model string) (PriceEntry, bool) {
	if entry, ok := ResolvePrice(overrides, cat, model); ok {
		return entry, true
	}
	base := provider
	if i := strings.IndexByte(base, '#'); i >= 0 {
		base = base[:i]
	}
	if alias := aliases[PriceAliasKey(base, model)]; alias != "" && alias != model {
		return ResolvePrice(overrides, cat, alias)
	}
	return PriceEntry{}, false
}

// ComputeCost prices one analytics bucket in USD.
func ComputeCost(input, output, cacheRead, cacheCreation uint64, entry PriceEntry) float64 {
	return float64(input)*entry.Prompt +
		float64(output)*entry.Completion +
		float64(cacheRead)*entry.CacheRead +
		float64(cacheCreation)*entry.CacheWrite
}

// PricingCachePath is the on-disk pricing catalog cache location.
func PricingCachePath(homeDir string) string {
	return filepath.Join(homeDir, ".model-proxy", "pricing_cache.json")
}

// LoadCachedPricing returns the persisted price catalog without touching the network.
func LoadCachedPricing(path string) (*PriceCatalog, error) {
	return loadPriceCache(path)
}

func loadPriceCache(path string) (*PriceCatalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var cat PriceCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, err
	}
	if cat.ByModel == nil {
		cat.ByModel = map[string]PriceEntry{}
	}
	return &cat, nil
}

func savePriceCache(path string, cat *PriceCatalog) error {
	data, err := json.Marshal(cat)
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}

// EnsureFreshPricing returns a usable price catalog while preserving stale-cache
// fallback: fresh uses the cache; stale or forced sends a conditional request;
// 304 refreshes metadata; 200 rebuilds the catalog.
func EnsureFreshPricing(options RefreshOptions) (*PriceCatalog, error) {
	if options.TTL <= 0 {
		options.TTL = DefaultTTL
	}
	cached, _ := loadPriceCache(options.CacheFile)
	if !options.Force && cached != nil && time.Since(cached.FetchedAt) < options.TTL {
		return cached, nil
	}

	etag := ""
	if cached != nil {
		etag = cached.Etag
	}
	if options.Fetch == nil {
		return EmptyPricing(), fmt.Errorf("pricing fetch function is nil")
	}
	status, body, newEtag, err := options.Fetch(options.Endpoint, etag)
	if err != nil {
		if cached != nil {
			warn(options.Warnings, "model-proxy: pricing source unreachable (%v); using catalog cached %s ago\n", err, age(cached.FetchedAt))
			return cached, nil
		}
		return EmptyPricing(), fmt.Errorf("pricing source unreachable and no cached catalog: %w", err)
	}

	switch status {
	case http.StatusNotModified:
		if cached == nil {
			return EmptyPricing(), nil
		}
		cached.FetchedAt = time.Now()
		if newEtag != "" {
			cached.Etag = newEtag
		}
		_ = savePriceCache(options.CacheFile, cached)
		return cached, nil
	case http.StatusOK:
		fresh, err := parseOpenRouter(body)
		if err != nil {
			if cached != nil {
				warn(options.Warnings, "model-proxy: %v; using catalog cached %s ago\n", err, age(cached.FetchedAt))
				return cached, nil
			}
			return EmptyPricing(), err
		}
		fresh.FetchedAt = time.Now()
		fresh.Etag = newEtag
		_ = savePriceCache(options.CacheFile, fresh)
		return fresh, nil
	default:
		if cached != nil {
			return cached, nil
		}
		return EmptyPricing(), nil
	}
}
