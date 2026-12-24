# xboard-node

Customized node backend for [Xboard](https://github.com/cedar2025/Xboard) maintained at [zwhy-cs/Xboard-Node](https://github.com/zwhy-cs/Xboard-Node). Powered by upstream [xtls/xray-core](https://github.com/XTLS/Xray-core) (latest stable).

> **Disclaimer**: This project is for educational and learning purposes only.

## Features

- Target OS: **Debian 12 (bookworm)** with `systemd` (native binary deployment, no Docker)
- Kernel: Upstream **xtls/xray-core** (latest stable) with log level fixed to `warning`
- Protocols: **VLESS REALITY** (`vless` + `tls=2`) and **Shadowsocks** (traditional AEAD & SS-2022)
- Sync: WebSocket push + REST polling dual channel with real-time hot reload & subscription-reset revocation
- DNS & Routing: Fixed IPv4-only Google DoH (`https+local://8.8.8.8/dns-query`, `https+local://8.8.4.4/dns-query`, `queryStrategy: "UseIPv4"` + outbound `ForceIPv4`) and Xray official default routing (`domainStrategy: "AsIs"`, `rules: []`)
- Deploy modes: **Node mode** and **Machine mode**

## Install (Debian 12 systemd)

```bash
# Node mode
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | \
  sudo bash -s -- --mode node --panel https://panel.example.com --token TOKEN --node-id 1

# Machine mode
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | \
  sudo bash -s -- --mode machine --panel https://panel.example.com --token TOKEN --machine-id 1
```

## Management (`xbctl`)

Run `sudo xbctl` directly for the interactive menu, or invoke any of the three commands:

```bash
sudo xbctl status                     # View Xboard-Node status + latest xray logs (supports -n N)
sudo xbctl uninstall [--yes]          # Completely remove Xboard-Node (service, binaries, configs & data)
sudo xbctl restart                    # Restart Xboard-Node service and verify health
```

The same three actions are also supported via `install.sh` (`status` / `restart` delegate to `xbctl` when installed; `uninstall` always executes the script's latest full purge logic directly for both Node mode and Machine mode):

```bash
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- status
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- uninstall --yes
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- restart
```

## License

MPL-2.0
