package kernel

import (
	"testing"

	"github.com/cedar2025/xboard-node/internal/model"
)

func TestNeedsGeoAndCustomRoutesHavePrefix(t *testing.T) {
	routes := []model.RouteRule{
		{ID: 1, Match: []string{"geoip:cn", "example.com"}, Action: "block"},
		{ID: 2, Match: []string{"geosite:ads"}, Action: "block"},
	}
	if !NeedsGeoIP(routes) {
		t.Fatal("expected NeedsGeoIP to detect geoip:cn")
	}
	if !NeedsGeoSite(routes) {
		t.Fatal("expected NeedsGeoSite to detect geosite:ads")
	}

	customIPAny := []map[string]any{
		{"type": "field", "ip": []any{"127.0.0.1", "geoip:private"}, "outboundTag": "block"},
	}
	if !CustomRoutesHavePrefix(customIPAny, "ip", "geoip:") {
		t.Fatal("expected CustomRoutesHavePrefix to detect geoip: in []any")
	}
	if CustomRoutesHavePrefix(customIPAny, "domain", "geosite:") {
		t.Fatal("unexpected geosite match when only ip rule is present")
	}

	customDomainStr := []map[string]any{
		{"type": "field", "domain": []string{"geosite:cn"}, "outboundTag": "direct"},
	}
	if !CustomRoutesHavePrefix(customDomainStr, "domain", "geosite:") {
		t.Fatal("expected CustomRoutesHavePrefix to detect geosite: in []string")
	}

	customSingleStr := []map[string]any{
		{"type": "field", "domain": "geosite:category-ads-all", "outboundTag": "block"},
	}
	if !CustomRoutesHavePrefix(customSingleStr, "domain", "geosite:") {
		t.Fatal("expected CustomRoutesHavePrefix to detect geosite: in string")
	}
}
