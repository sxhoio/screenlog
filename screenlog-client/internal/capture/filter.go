package capture

import (
	"strings"
	"sync"
)

// AppFilter checks whether the foreground application should be excluded from
// capture (for example password managers).
type AppFilter struct {
	mu        sync.RWMutex
	names     map[string]struct{}
	bundleIDs map[string]struct{}
}

// NewAppFilter builds a case-insensitive filter from app names and bundle IDs.
func NewAppFilter(appNames, bundleIDs []string) *AppFilter {
	f := &AppFilter{}
	f.Update(appNames, bundleIDs)
	return f
}

// Update replaces the excluded app lists atomically.
func (f *AppFilter) Update(appNames, bundleIDs []string) {
	names := make(map[string]struct{}, len(appNames))
	for _, n := range appNames {
		if k := normalize(n); k != "" {
			names[k] = struct{}{}
		}
	}
	bundles := make(map[string]struct{}, len(bundleIDs))
	for _, b := range bundleIDs {
		if k := normalize(b); k != "" {
			bundles[k] = struct{}{}
		}
	}
	f.mu.Lock()
	f.names = names
	f.bundleIDs = bundles
	f.mu.Unlock()
}

// IsExcluded reports whether appName or bundleID matches an exclusion rule.
func (f *AppFilter) IsExcluded(appName, bundleID string) bool {
	if f == nil {
		return false
	}
	normName := normalize(appName)
	normBundle := normalize(bundleID)

	f.mu.RLock()
	defer f.mu.RUnlock()

	if normName != "" {
		if _, ok := f.names[normName]; ok {
			return true
		}
	}
	if normBundle != "" {
		if _, ok := f.bundleIDs[normBundle]; ok {
			return true
		}
		for blocked := range f.bundleIDs {
			if strings.HasPrefix(normBundle, blocked+".") {
				return true
			}
		}
	}
	return false
}

func normalize(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
