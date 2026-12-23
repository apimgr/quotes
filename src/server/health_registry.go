package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apimgr/quotes/src/blocklists"
	"github.com/apimgr/quotes/src/catalog"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/geoip"
	"github.com/apimgr/quotes/src/vulndb"
)

const healthDatasetRefresh = time.Minute
const geoIPMaxAge = 21 * 24 * time.Hour

type healthDatasetCheck struct {
	Key      string
	Status   string
	Critical bool
}

type healthRegistryEntry struct {
	key      string
	critical bool
	check    func() string
}

type healthRegistry struct {
	mu      sync.Mutex
	entries []healthRegistryEntry
	checked time.Time
	cached  []healthDatasetCheck
}

func newHealthRegistry() *healthRegistry {
	return &healthRegistry{}
}

var activeHealthRegistry atomic.Pointer[healthRegistry]

// RefreshHealthProbes updates the cached dataset health checks.
func RefreshHealthProbes() {
	if registry := activeHealthRegistry.Load(); registry != nil {
		registry.Snapshot(time.Now())
	}
}

func (registry *healthRegistry) Register(key string, critical bool, check func() string) {
	key = strings.TrimSpace(key)
	if registry == nil || key == "" || check == nil {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for _, entry := range registry.entries {
		if entry.key == key {
			return
		}
	}
	registry.entries = append(registry.entries, healthRegistryEntry{key: key, critical: critical, check: check})
}

func (registry *healthRegistry) Invalidate() {
	if registry == nil {
		return
	}
	registry.mu.Lock()
	registry.checked = time.Time{}
	registry.cached = nil
	registry.mu.Unlock()
}

func (registry *healthRegistry) Snapshot(now time.Time) []healthDatasetCheck {
	if registry == nil {
		return nil
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if !registry.checked.IsZero() && now.Sub(registry.checked) < healthDatasetRefresh {
		return append([]healthDatasetCheck(nil), registry.cached...)
	}
	checks := make([]healthDatasetCheck, 0, len(registry.entries))
	for _, entry := range registry.entries {
		status := entry.check()
		if status == "" {
			continue
		}
		if status != "ok" && status != "degraded" && status != "error" {
			status = "error"
		}
		checks = append(checks, healthDatasetCheck{Key: entry.key, Status: status, Critical: entry.critical})
	}
	registry.checked = now
	registry.cached = append(registry.cached[:0], checks...)
	return append([]healthDatasetCheck(nil), checks...)
}

func buildApplicationHealthRegistry(store *catalog.Catalog, geoManager *geoip.Manager, geoEnabled bool, optional ...any) *healthRegistry {
	registry := newHealthRegistry()
	for _, category := range catalog.Names() {
		category := category
		registry.Register("data_"+category, true, func() string {
			if store == nil || store.Categories()[category] == 0 {
				return "error"
			}
			return "ok"
		})
	}
	if geoEnabled {
		if geoManager != nil {
			geoManager.OnHealthChange(registry.Invalidate)
		}
		for _, database := range []struct {
			key      string
			filename string
		}{
			{key: "geoip_asn", filename: geoip.ASNDatabase},
			{key: "geoip_country", filename: geoip.CountryDatabase},
			{key: "geoip_city_ipv4", filename: geoip.CityIPv4Database},
			{key: "geoip_city_ipv6", filename: geoip.CityIPv6Database},
		} {
			database := database
			registry.Register(database.key, false, func() string {
				if geoManager == nil {
					return "degraded"
				}
				return geoManager.HealthStatus(database.filename, time.Now(), geoIPMaxAge)
			})
		}
	}
	var blocklistManager *blocklists.Manager
	var blocklistConfig config.BlocklistsConfig
	var vulnerabilityDB *vulndb.Manager
	if len(optional) > 0 {
		blocklistManager, _ = optional[0].(*blocklists.Manager)
	}
	if len(optional) > 1 {
		blocklistConfig, _ = optional[1].(config.BlocklistsConfig)
	}
	if len(optional) > 2 {
		vulnerabilityDB, _ = optional[2].(*vulndb.Manager)
	}
	if blocklistConfig.Enabled {
		checks := []blocklists.Health(nil)
		if blocklistManager != nil {
			checks = blocklistManager.HealthForSources(blocklists.Config{Enabled: true, ExtraSources: blocklistSources(blocklistConfig)}, time.Now())
		} else {
			for _, source := range blocklistConfig.ExtraSources {
				if source.Enabled == nil || *source.Enabled {
					checks = append(checks, blocklists.Health{Name: "blocklist_" + source.ID, Status: "degraded"})
				}
			}
			checks = append(checks, blocklists.Health{Name: "blocklist_firehol_level1", Status: "degraded"})
		}
		for _, check := range checks {
			check := check
			registry.Register(check.Name, false, func() string { return check.Status })
		}
	}
	if vulnerabilityDB != nil {
		for _, check := range vulnerabilityDB.Health(time.Now()) {
			check := check
			registry.Register(check.Name, false, func() string { return check.Status })
		}
	} else {
		registry.Register("cve_nvd", false, func() string { return "error" })
	}
	return registry
}

func blocklistSources(cfg config.BlocklistsConfig) []blocklists.Source {
	sources := make([]blocklists.Source, 0, len(cfg.ExtraSources))
	for _, source := range cfg.ExtraSources {
		enabled := source.Enabled == nil || *source.Enabled
		sources = append(sources, blocklists.Source{ID: source.ID, Type: blocklists.EntryType(source.Type), URL: source.URL, Enabled: enabled})
	}
	return sources
}

func healthDatasetStatus(registry *healthRegistry, now time.Time) (checks []healthDatasetCheck, degraded, unhealthy bool) {
	checks = registry.Snapshot(now)
	for _, check := range checks {
		switch check.Status {
		case "degraded":
			degraded = true
		case "error":
			if check.Critical {
				unhealthy = true
			} else {
				degraded = true
			}
		}
	}
	return checks, degraded, unhealthy
}

func (checks healthChecks) MarshalJSON() ([]byte, error) {
	type orderedCore struct {
		Database  string `json:"database"`
		Cache     string `json:"cache"`
		Disk      string `json:"disk"`
		Scheduler string `json:"scheduler"`
		Tor       string `json:"tor,omitempty"`
		I2P       string `json:"i2p,omitempty"`
	}
	core, err := json.Marshal(orderedCore{Database: checks.Database, Cache: checks.Cache, Disk: checks.Disk, Scheduler: checks.Scheduler, Tor: checks.Tor, I2P: checks.I2P})
	if err != nil {
		return nil, err
	}
	if len(checks.Datasets) == 0 {
		return core, nil
	}
	var output bytes.Buffer
	output.Grow(len(core) + len(checks.Datasets)*32)
	output.Write(core[:len(core)-1])
	for _, check := range checks.Datasets {
		if check.Key == "" || (check.Status != "ok" && check.Status != "degraded" && check.Status != "error") {
			continue
		}
		key, marshalErr := json.Marshal(check.Key)
		if marshalErr != nil {
			return nil, marshalErr
		}
		value, marshalErr := json.Marshal(check.Status)
		if marshalErr != nil {
			return nil, marshalErr
		}
		output.WriteByte(',')
		output.Write(key)
		output.WriteByte(':')
		output.Write(value)
	}
	output.WriteByte('}')
	if !json.Valid(output.Bytes()) {
		return nil, fmt.Errorf("invalid health checks JSON")
	}
	return output.Bytes(), nil
}
