# xboard-node

Node backend for [Xboard](https://github.com/cedar2025/Xboard). Powered by upstream [xtls/xray-core](https://github.com/XTLS/Xray-core) (latest stable).

> **Disclaimer**: This project is for educational and learning purposes only.

## Features

- Protocols: **VLESS REALITY** (`vless` + `tls=2`) and **Shadowsocks** (traditional & SS-2022)
- Sync: WebSocket push + REST polling dual channel with real-time hot reload & subscription-reset revocation
- DNS & Routing: Fixed IPv4-only DNS (`8.8.8.8`, `8.8.4.4`, `UseIPv4` + Freedom `ForceIPv4`) and Xray official default routing (`AsIs`, empty rules)
- Deploy modes: Node mode, Machine mode

## Install

### Installer (Linux systemd)

```bash
# Node mode
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | \
  sudo bash -s -- --mode node --panel https://panel.example.com --token TOKEN --node-id 1

# Machine mode
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | \
  sudo bash -s -- --mode machine --panel https://panel.example.com --token TOKEN --machine-id 1
```

### Docker

```bash
docker run -d --restart=always --network=host \
  -e apiHost=https://panel.com -e apiKey=TOKEN -e nodeID=1 \
  ghcr.io/zwhy-cs/xboard-node:latest
```

## Management (`xbctl`)

Run `sudo xbctl` directly for the interactive menu, or invoke any of the four commands:

```bash
sudo xbctl status        # View Xboard-Node status + latest 20 xray logs
sudo xbctl uninstall     # Completely remove Xboard-Node (service, binaries, configs & data)
sudo xbctl upgrade       # Upgrade existing Node/Machine installation (auto rollback on failure)
sudo xbctl restart       # Restart Xboard-Node service and verify health
```

The same four actions are also supported via `install.sh`:

```bash
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- status
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- uninstall --yes
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- upgrade
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- restart
```

## License

MPL-2.0.
