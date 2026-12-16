# Custom Routes

> **Default Behavior**:
> - **Target OS & Kernel**: Debian 12 (`systemd`) native binary deployment (no Docker); upstream `xtls/xray-core` with log level fixed to `warning`.
> - **Default routing**: When no explicit route rules are configured, Xboard-Node emits Xray's official default routing configuration (`"domainStrategy": "AsIs"`, `"rules": []`), sending all traffic to the default `direct` outbound without extra built-in blocking or sniffing overhead.
> - **Fixed DNS**: DNS is strictly locked to IPv4-only Google DoH (`https+local://8.8.8.8/dns-query`, `https+local://8.8.4.4/dns-query`, `queryStrategy: "UseIPv4"`, outbound `ForceIPv4`) and cannot be overridden by route or custom config settings.
> - **Inbound protocols**: Only **VLESS REALITY** and **Shadowsocks** inbound nodes are supported.

This document describes optional routing overrides when panel routes or local `kernel.custom_route` rules are explicitly configured.

## Quick Example

```json
{
  "custom_route_rules": [
    {
      "name": "direct-example",
      "match": {"domain_suffixes": ["example.com"]},
      "action": {"type": "direct"}
    },
    {
      "name": "block-ads",
      "match": {"domains": ["ads.example.com"]},
      "action": {"type": "block"}
    },
    {
      "name": "route-socks",
      "match": {"ip_cidrs": ["1.1.1.0/24"], "ports": ["80", "443"]},
      "action": {"type": "route", "target": "upstream-socks"}
    }
  ]
}
```

## Match Conditions

| Condition | Description | Example |
|-----------|-------------|---------|
| `domains` | Exact domain match | `["api.example.com"]` |
| `domain_suffixes` | Suffix match | `["example.com"]` |
| `ip_cidrs` | IP CIDR ranges | `["10.0.0.0/8"]` |
| `ports` | Port (single or range) | `["443", "8000-9000"]` |
| `networks` | Transport protocol | `["tcp"]` or `["udp"]` |
| `source_cidrs` | Source IP CIDR | `["192.168.1.0/24"]` |
| `source_ports` | Source port | `["1024-65535"]` |

## Action Types

| Action | Description |
|--------|-------------|
| `{"type": "direct"}` | Direct connection via the default `direct` outbound |
| `{"type": "block"}` | Drop connection via `blackhole` |
| `{"type": "route", "target": "tag"}` | Route to a defined outbound tag |

## Application Order

1. Structured `custom_route_rules` (highest priority)
2. Raw `custom_routes` / local `kernel.custom_route`
3. Panel routes

When all three lists are empty, Xray official default routing (`domainStrategy: "AsIs"`, `rules: []`) is used as-is.
