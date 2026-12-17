package kernel

import (
	"strings"

	"github.com/cedar2025/xboard-node/internal/model"
)

// NeedsGeoIP returns true when any panel route rule contains a "geoip:" match entry.
func NeedsGeoIP(routes []model.RouteRule) bool {
	for _, r := range routes {
		for _, m := range r.Match {
			if strings.HasPrefix(m, "geoip:") {
				return true
			}
		}
	}
	return false
}

// NeedsGeoSite returns true when any panel route rule contains a "geosite:" match entry.
func NeedsGeoSite(routes []model.RouteRule) bool {
	for _, r := range routes {
		for _, m := range r.Match {
			if strings.HasPrefix(m, "geosite:") {
				return true
			}
		}
	}
	return false
}

// CustomRoutesHavePrefix returns true when any custom route rule's "ip" or
// "domain" matcher contains an entry starting with prefix (e.g. "geoip:" or "geosite:").
func CustomRoutesHavePrefix(customRoutes []map[string]any, field, prefix string) bool {
	for _, rule := range customRoutes {
		if rule == nil {
			continue
		}
		switch v := rule[field].(type) {
		case string:
			if strings.HasPrefix(strings.TrimSpace(v), prefix) {
				return true
			}
		case []string:
			for _, item := range v {
				if strings.HasPrefix(strings.TrimSpace(item), prefix) {
					return true
				}
			}
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && strings.HasPrefix(strings.TrimSpace(s), prefix) {
					return true
				}
			}
		}
	}
	return false
}
