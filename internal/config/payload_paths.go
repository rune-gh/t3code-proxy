package config

import (
	"maps"
	"slices"
	"strings"
)

// Touches reports whether any rule edits or tests the top-level field, for any model or protocol.
// A path that starts with a modifier (@) can reach every field and counts as well.
func (p PayloadConfig) Touches(field string) bool {
	hit := func(path string) bool {
		rest, found := strings.CutPrefix(strings.TrimSpace(path), field)
		return found && (rest == "" || strings.ContainsAny(rest[:1], ".|#")) || strings.HasPrefix(strings.TrimSpace(path), "@")
	}
	tested := func(model PayloadModelRule) bool {
		for _, condition := range slices.Concat(model.Match, model.NotMatch) {
			if slices.ContainsFunc(slices.Collect(maps.Keys(condition)), hit) {
				return true
			}
		}
		return slices.ContainsFunc(model.Exist, hit) || slices.ContainsFunc(model.NotExist, hit)
	}
	for _, rule := range slices.Concat(p.Default, p.DefaultRaw, p.Override, p.OverrideRaw) {
		if slices.ContainsFunc(slices.Collect(maps.Keys(rule.Params)), hit) || slices.ContainsFunc(rule.Models, tested) {
			return true
		}
	}
	return slices.ContainsFunc(p.Filter, func(rule PayloadFilterRule) bool {
		return slices.ContainsFunc(rule.Params, hit) || slices.ContainsFunc(rule.Models, tested)
	})
}
