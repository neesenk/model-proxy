package web

import (
	"bytes"
	"fmt"
	"math"
	"strconv"

	"gopkg.in/yaml.v3"

	configdomain "model-proxy/internal/config"
)

func (s *AdminService) editConfigNode(mutate func(*yaml.Node) error) error {
	// The whole load→mutate→write span runs under the config file lock:
	// AddPreset and the CLI `add` command RMW the same config.yaml (the CLI
	// from another process); without the lock the later writer's rename
	// silently discards the earlier writer's change.
	configFile := s.currentConfigFile()
	return configdomain.WithConfigLock(configFile, func() error {
		root, err := configdomain.LoadNode(configFile)
		if err != nil {
			return err
		}
		if configdomain.MapNode(root) == nil {
			return fmt.Errorf("config is not a YAML mapping")
		}
		if err := mutate(root); err != nil {
			return err
		}
		var buffer bytes.Buffer
		encoder := yaml.NewEncoder(&buffer)
		encoder.SetIndent(2)
		if err := encoder.Encode(root); err != nil {
			return err
		}
		if err := encoder.Close(); err != nil {
			return err
		}
		return s.saveAndReloadUnderLock(configFile, buffer.Bytes())
	})
}

func (s *AdminService) editGeneral(data map[string]any) error {
	return s.editConfigNode(func(root *yaml.Node) error {
		for _, key := range []string{"listen", "log_level", "log_file"} {
			if value, ok := data[key]; ok {
				applyScalar(root, key, value)
			}
		}
		return nil
	})
}

func (s *AdminService) editScheduling(data map[string]any) error {
	return s.editConfigNode(func(root *yaml.Node) error {
		scheduling := configdomain.ChildMap(root, "scheduling")
		for _, key := range []string{
			"circuit_threshold",
			"circuit_cooldown",
			"circuit_persist",
			"rate_limit_backoff",
			"quota_cooldown",
			"model_lockout",
			"retry_wait",
			"upstream_timeout",
			"sticky_dwell",
			"load_balance_dwell",
			"quota_poll_interval",
			"quota_switch_margin",
		} {
			if value, ok := data[key]; ok {
				applyScalar(scheduling, key, value)
			}
		}
		return nil
	})
}

// editRequestLog / editStats mutate the scalar request_log and stats
// blocks. Both blocks are restart-only at
// runtime (logger/stats store are built once at startup), but the write itself
// is the same validate+save+reload pipeline as every other edit — the UI owns
// the "restart required" hint (docs/engineering/pitfalls.md #29/#31).
func (s *AdminService) editRequestLog(data map[string]any) error {
	return s.editConfigNode(func(root *yaml.Node) error {
		requestLog := configdomain.ChildMap(root, "request_log")
		for _, key := range []string{"enabled", "dir", "max_file_size", "max_body_bytes", "retention", "hot_retention", "mcp_split", "mcp_dir"} {
			if value, ok := data[key]; ok {
				applyScalar(requestLog, key, value)
			}
		}
		return nil
	})
}

func (s *AdminService) editStats(data map[string]any) error {
	return s.editConfigNode(func(root *yaml.Node) error {
		stats := configdomain.ChildMap(root, "stats")
		for _, key := range []string{"db_path", "retention"} {
			if value, ok := data[key]; ok {
				applyScalar(stats, key, value)
			}
		}
		return nil
	})
}

// applyScalar writes a form value as a YAML scalar: nil deletes the key (the
// form's "revert to default" signal — the code default then applies again).
// parent may be the document root or a child mapping.
func applyScalar(parent *yaml.Node, key string, value any) {
	target := parent
	if target != nil && target.Kind == yaml.DocumentNode && len(target.Content) > 0 {
		target = target.Content[0]
	}
	if target == nil {
		return
	}
	if value == nil {
		configdomain.DeleteKey(target, key)
		return
	}
	configdomain.SetChildScalar(target, key, scalarString(value))
}

// scalarString renders a JSON-decoded form value without float artifacts:
// json numbers arrive as float64, and fmt.Sprint would turn 1073741824 into
// "1.073741824e+09" (which YAML would then store as a string). Integral floats
// become plain integers; everything else keeps its shortest exact form.
func scalarString(value any) string {
	if number, ok := value.(float64); ok {
		if number == math.Trunc(number) && math.Abs(number) < 1e15 {
			return strconv.FormatInt(int64(number), 10)
		}
		return strconv.FormatFloat(number, 'f', -1, 64)
	}
	return fmt.Sprint(value)
}

func (s *AdminService) editStructured(kind, name string, data map[string]any) error {
	// Providers live in the provider.json store, not config.yaml — the whole
	// kind routes to the store mutation (validate → save → hot-reload →
	// rollback on a failed reload, the same contract the yaml kinds keep).
	if kind == "provider" {
		return s.editProvider(name, data)
	}
	if data["delete"] == true {
		return s.editConfigNode(func(root *yaml.Node) error {
			configdomain.DeleteKey(configdomain.ChildMap(root, "routes"), name)
			return nil
		})
	}
	return s.editConfigNode(func(root *yaml.Node) error {
		switch kind {
		case "route":
			// data.strategy semantics (docs/web-api.md): absent = preserve the
			// existing declaration (a targets-only edit must not reset strategy);
			// null or "" = strip the declaration (back to the default quota);
			// "quota" = explicit declaration, EXCEPT on a route that never
			// declared one (the list form stays untouched — quota IS the
			// default); "load_balance" = declare the rotation strategy.
			targets, hasTargets := data["targets"]
			strategyRaw, hasStrategy := data["strategy"]
			strategy, _ := strategyRaw.(string) // null stays "" = strip
			if !hasTargets && !hasStrategy {
				break
			}
			routes := configdomain.ChildMap(root, "routes")
			existing := configdomain.ChildNode(routes, name)
			existingStrategy := routeDeclaredStrategy(existing)
			if !hasTargets {
				// Strategy-only edit: rewrite only the strategy declaration and
				// keep the route's targets node verbatim (comments preserved).
				if existing == nil {
					return fmt.Errorf("route %q: not found — add targets first", name)
				}
				configdomain.SetChildNode(routes, name, routeNodeWithStrategy(existing, strategy))
				break
			}
			node := configdomain.MustEncode(targets)
			// Resolve the declaration the edited route carries.
			declared := existingStrategy
			if hasStrategy {
				declared = strategy
				if strategy == configdomain.RouteStrategyQuota && existingStrategy == "" {
					declared = "" // quota on an undeclared route changes nothing
				}
			}
			if declared != "" {
				mapped := yaml.Node{Kind: yaml.MappingNode}
				configdomain.SetChildScalar(&mapped, "strategy", declared)
				configdomain.SetChildNode(&mapped, "targets", node)
				node = &mapped
			}
			configdomain.SetChildNode(routes, name, node)
		}
		return nil
	})
}

// routeDeclaredStrategy reads a route node's declared scheduling strategy
// ("" for the list form or a missing/empty strategy scalar).
func routeDeclaredStrategy(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	if s := configdomain.ChildNode(node, "strategy"); s != nil && s.Kind == yaml.ScalarNode && s.Value != "" {
		return s.Value
	}
	return ""
}

// routeNodeWithStrategy rewrites ONLY the strategy declaration of an existing
// route node, keeping its targets (and their comments) verbatim: map-form
// routes get the strategy scalar set/removed in place; list-form routes are
// wrapped into the map form around the untouched list.
func routeNodeWithStrategy(existing *yaml.Node, strategy string) *yaml.Node {
	if existing.Kind == yaml.MappingNode {
		if strategy == "" {
			configdomain.DeleteKey(existing, "strategy")
		} else {
			configdomain.SetChildScalar(existing, "strategy", strategy)
		}
		return existing
	}
	if strategy == "" {
		return existing
	}
	mapped := yaml.Node{Kind: yaml.MappingNode}
	configdomain.SetChildScalar(&mapped, "strategy", strategy)
	configdomain.SetChildNode(&mapped, "targets", existing)
	return &mapped
}
