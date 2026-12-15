# xboard-node

Node backend for [Xboard](https://github.com/cedar2025/Xboard). Powered by upstream [xtls/xray-core](https://github.com/XTLS/Xray-core).

> **Disclaimer**: This project is for educational and learning purposes only.

## Features

- Protocols: VMess, VLESS (Reality / Vision / Encryption / XHTTP), Trojan (TLS / Reality), Shadowsocks / SS-2022, Hysteria2 (Salamander), SOCKS, HTTP
- Sync: WebSocket push + REST polling dual channel
- User controls: speed limit, device limit, alive-IP tracking, hot update
- Deploy modes: node mode, machine mode, standalone mode
- Multi-instance: single process binding multiple panels / nodes

## Install

### Docker

```bash
docker run -d --restart=always --network=host \
  -e apiHost=https://panel.com -e apiKey=TOKEN -e nodeID=1 \
  ghcr.io/zwhy-cs/xboard-node:latest
```

### Docker Compose

```bash
git clone -b compose --depth 1 https://github.com/zwhy-cs/Xboard-Node.git
cd xboard-node
vim config/config.yml   # set panel.url / token / node_id
docker compose up -d
```

### Installer (Linux systemd)

```bash
# Node mode
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | \
  sudo bash -s -- --mode node --panel https://panel.example.com --token TOKEN --node-id 1

# Machine mode
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | \
  sudo bash -s -- --mode machine --panel https://panel.example.com --token TOKEN --machine-id 1

# Upgrade existing Node mode or Machine mode installation (preserves config & credentials)
sudo xbctl upgrade
# Or via install.sh:
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- upgrade

# Complete uninstall (Node mode / Machine mode — removes service, binaries, configs, certs & data)
sudo xbctl uninstall --purge --yes
# Or via install.sh:
curl -fsSL https://raw.githubusercontent.com/zwhy-cs/Xboard-Node/dev/install.sh | sudo bash -s -- uninstall --purge --yes
```

## xbctl

Run `xbctl` after installation for help. Common commands:

```bash
xbctl list                          # list all instances
xbctl status                        # running status
xbctl bind add-node --panel URL --token TOKEN --node-id 1
xbctl bind add-machine --panel URL --token TOKEN --machine-id 1
xbctl bind remove-node --panel URL --node-id 1
xbctl service restart
xbctl upgrade                       # upgrade binaries & verify health (auto rollback on failure)
xbctl uninstall --purge --yes       # completely remove service, binaries, configs & data
```

## Configuration

Legacy single-panel config is fully compatible. Appending bindings auto-migrates to `instances` format. See `config.yml.example`.

## Extensions

- Custom routes: [docs-custom-routes.md](docs-custom-routes.md)
- Custom outbounds: [docs-custom-outbounds.md](docs-custom-outbounds.md)
- DNS providers (ACME DNS-01): [docs-dns-providers.md](docs-dns-providers.md)

## License

MPL-2.0.
