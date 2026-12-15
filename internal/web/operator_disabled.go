package web

import (
	"slices"
	"strings"
)

// targetOperatorDisabled mirrors scheduling's TargetDisabled for callers that
// hold the detached provider → models override projection (the DisabledModels
// port) instead of the Manager: a target is operator-disabled when its model
// is listed under the target's own provider key or — for a pool virtual key
// ("name#id") — under the parent's config-level key. A nil or empty
// projection disables nothing.
func targetOperatorDisabled(disabled map[string][]string, provider, model string) bool {
	if len(disabled) == 0 {
		return false
	}
	if slices.Contains(disabled[provider], model) {
		return true
	}
	parent, _, virtual := strings.Cut(provider, "#")
	return virtual && slices.Contains(disabled[parent], model)
}
