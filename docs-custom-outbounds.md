# Custom Outbounds

> **Scope Note**:
> - **Target OS & Runtime**: Debian 12 (`systemd`) native binary deployment (no Docker); upstream `xtls/xray-core` with log level fixed to `warning`.
> - **Inbound node protocols** supported by this fork are strictly limited to **VLESS REALITY** (`vless` + `tls=2`) and **Shadowsocks** (traditional AEAD & SS-2022).
> - **Default outbound & routing**: By default, `direct` (`freedom`) is always placed at `outbounds[0]` and routing uses Xray's official default (`domainStrategy: "AsIs"`, `rules: []`).
> - **DNS & IPv4-only enforcement**: DNS is strictly fixed to Google DoH (`https+local://8.8.8.8/dns-query`, `https+local://8.8.4.4/dns-query`) with `queryStrategy: "UseIPv4"` and cannot be overridden. Every domain-resolving outbound automatically receives `streamSettings.sockopt.domainStrategy: "ForceIPv4"`.

This document describes optional panel-delivered (`custom_outbounds`) or local (`kernel.custom_outbound`) **outbound** definitions for Xray-core.

## Quick Example

```json
{
  "custom_outbounds": [
    {
      "tag": "upstream-socks",
      "protocol": "socks",
      "settings": {
        "servers": [{"address": "1.2.3.4", "port": 1080}]
      }
    }
  ]
}
```

## Core Fields

| Field | Required | Description |
|-------|----------|-------------|
| `tag` | Yes | Outbound tag referenced by routing rules (`direct` is reserved as the default first outbound) |
| `protocol` | Yes | Xray-core outbound protocol (for example `freedom`, `blackhole`, `socks`, `http`, `vless`, `shadowsocks`, `dns`, `loopback`) |
| `settings` | Yes | Xray-core outbound protocol settings |
| `proxy_tag` | No | Optional chained outbound tag (mapped to `streamSettings.sockopt.dialerProxy`) |

## Notes

- Custom outbounds are optional; if not configured, all traffic leaves through the default `direct` outbound.
- Any `dns`, `log`, or outbound IPv6 resolution settings in custom configs are ignored/overridden so IPv4-only resolution via Google DoH (`https+local://8.8.8.8/dns-query`, `https+local://8.8.4.4/dns-query`) and `warning` kernel log level are always preserved.
