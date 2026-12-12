package forward

import (
	"model-proxy/internal/catalog"
	"model-proxy/internal/provider"
	"model-proxy/internal/runtime/wirecap"
)

// Snapshot is one immutable view of reload-swapped runtime dependencies.
// A request captures it once and keeps using the same config generation through
// scheduling, failover, protocol conversion, and any cooldown retry. The
// single-capture red line lives at the caller (internal/app's
// Proxy.SnapshotRuntime takes the lock); asynchronous branches only ever see
// this frozen struct.
type Snapshot struct {
	Cfg            *Config
	Generation     uint64
	ModelCaps      wirecap.ModelView
	Providers      map[string]provider.Provider
	PoolIndex      map[string][]string
	ParentOf       map[string]string
	ExpandedRoutes map[string][]RouteTarget
	RouteKeys      map[string]bool
	Catalog        *catalog.Catalog
}
