package syncer

import (
	"reflect"
	"sort"
	"strings"
)

// flattenSettings returns the leaf values of cfg that fall under one of the
// include paths and under none of the exclude paths, keyed by dotted path.
// Arrays (e.g. dns.hosts) are treated as single leaves. Include paths missing
// from cfg are returned in missing.
func flattenSettings(cfg map[string]any, include, exclude []string) (leaves map[string]any, missing []string) {
	leaves = map[string]any{}
	for _, inc := range include {
		v, ok := lookup(cfg, inc)
		if !ok {
			missing = append(missing, inc)
			continue
		}
		walk(inc, v, func(path string, leaf any) {
			if !isExcluded(path, exclude) {
				leaves[path] = leaf
			}
		})
	}
	return leaves, missing
}

func lookup(cfg map[string]any, path string) (any, bool) {
	var cur any = cfg
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func walk(path string, v any, fn func(string, any)) {
	if m, ok := v.(map[string]any); ok {
		for k, child := range m {
			walk(path+"."+k, child, fn)
		}
		return
	}
	fn(path, v)
}

func isExcluded(path string, exclude []string) bool {
	for _, ex := range exclude {
		if path == ex || strings.HasPrefix(path, ex+".") {
			return true
		}
	}
	return false
}

// settingsDiff returns the dotted paths whose value on the secondary differs
// from the primary, sorted, and a nested patch object for PATCH /api/config.
func settingsDiff(primary, secondary map[string]any) (changed []string, patch map[string]any) {
	patch = map[string]any{}
	for path, want := range primary {
		have, ok := secondary[path]
		if ok && reflect.DeepEqual(want, have) {
			continue
		}
		changed = append(changed, path)
		setPath(patch, path, want)
	}
	sort.Strings(changed)
	return changed, patch
}

func setPath(m map[string]any, path string, v any) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[parts[len(parts)-1]] = v
}
