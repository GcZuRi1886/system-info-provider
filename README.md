# system-info-provider

A small Go daemon that streams system, workspace, Bluetooth, brightness, and media playback state as JSON. It can print to stdout or act as a Unix socket server for multiple subscribers.

## Features
- Periodic system stats: time, CPU, memory, battery, and network (including Wi-Fi SSID, signal, speeds, and VPN)
- Workspace updates for Hyprland, niri, or Mango WC
- Bluetooth adapter + device state via BlueZ (D-Bus)
- Currently playing media via MPRIS (D-Bus session bus), with remote cover art cached locally
- WiFi, wired and VPN state from NetworkManager (D-Bus) plus the Tailscale client
- Commands to act on all of the above: switch workspaces, control playback, set brightness, power off/reboot/suspend, manage WiFi, ethernet and VPN connections
- Output as JSON to stdout or over a Unix socket

## Requirements
- Linux (uses `/sys`, BlueZ, and Wayland compositor IPC)
- Go 1.25+
- For workspace data:
  - Hyprland (uses `HYPRLAND_INSTANCE_SIGNATURE` + IPC sockets),
  - niri (uses the IPC socket from `NIRI_SOCKET`, which niri sets for its session), or
  - Mango WC (requires `mmsg` in PATH)

## Build
```bash
go build -o system-info-provider
```

## Installation

### Nix (flake)
Build and run directly with flakes:
```bash
nix build
./result/bin/system-info-provider system
```

Or run without building an output path:
```bash
nix run . -- system
```

## Usage
The program expects a single argument that selects the data stream.

```bash
./system-info-provider <data_type>
```

Supported `data_type` values:
- `system` — periodic system stats
- `workspace` — compositor workspace state (Hyprland, niri, or Mango WC)
- `hyprland` — legacy alias for `workspace`
- `bluetooth` — BlueZ adapter + device state
- `brightness` — current screen brightness level
- `media` — currently playing media (MPRIS)
- `network` — WiFi, wired and VPN state (NetworkManager + Tailscale)
- `socket` — start the Unix socket server and broadcast all streams

To view the daemon's logs, use `logs [--follow]` (see [Logs](#logs)).

### Examples
Stream system info to stdout:
```bash
./system-info-provider system
```

Stream workspace changes:
```bash
./system-info-provider workspace
```

Start socket server:
```bash
./system-info-provider socket
```

The socket server listens on:
```
$XDG_RUNTIME_DIR/system-info-provider.sock
```

Typically this resolves to `/run/user/$UID/system-info-provider.sock`. The socket is owner-only (mode `0600`) and connections from other users are rejected, since clients can power off the machine and change the network. If another instance is already listening on the path, the server refuses to start instead of taking the socket over.

Clients can subscribe by sending lines like:
```
SUB SYSTEM
SUB WORKSPACE
SUB BLUETOOTH
SUB BRIGHTNESS
SUB MEDIA
SUB WIFI
SUB WIRED
SUB VPN
```

The server confirms each subscription with `OK subscribed to <TYPE>` (`HYPRLAND` is accepted as an alias for `WORKSPACE`), or replies `ERROR unknown subscription type`. For `WORKSPACE`, `BLUETOOTH`, `BRIGHTNESS`, `MEDIA`, `WIFI`, `WIRED`, and `VPN`, the client then receives an initial state snapshot immediately, followed by live updates as they occur. `SYSTEM` has no snapshot; its first message arrives with the next periodic update (every 3 seconds).

A client has to keep reading: one that falls 256 messages behind, or whose socket stays blocked for 10 seconds, is disconnected so it cannot hold up the others. Request lines are limited to 64 KiB; a longer one gets `ERROR line too long` and the connection is closed.

Clients can also send commands with `CMD <TYPE> <action> [arg]`. Everything after the action is the argument, so it may contain spaces (SSIDs, connection names):

| Command | Effect |
|---|---|
| `CMD MEDIA play-pause` / `play` / `pause` / `next` / `previous` | Playback control on the player the `media` stream reports |
| `CMD MEDIA seek 42.5` | Seek to an absolute position in seconds |
| `CMD WORKSPACE switch <n>` | Focus workspace `n` as listed in `workspace_list` (Hyprland, niri, Mango) |
| `CMD BRIGHTNESS set <0-100>` | Set the backlight in percent (through logind, no root needed) |
| `CMD BRIGHTNESS save` / `restore` | Remember the current backlight value / put it back |
| `CMD POWER poweroff` / `reboot` / `suspend` | Through logind |
| `CMD WIFI enable` / `disable` | Switch the WiFi radio |
| `CMD WIFI scan` | Request a scan; `scanning` is `true` until results arrive |
| `CMD WIFI connect <ssid>` | Use the saved profile of the SSID, or create one (NetworkManager asks a secret agent for the password) |
| `CMD WIFI disconnect` | Disconnect every WiFi device |
| `CMD WIRED autoconnect on` / `off` | Auto-connect for all ethernet profiles; `on` also connects idle ports, `off` disconnects them |
| `CMD WIRED prefer-wifi on` / `off` | Give ethernet profiles a worse route metric / DNS priority than WiFi (2000 / 200), or the defaults; reapplied without dropping the link |
| `CMD WIRED connect <iface>` / `disconnect <iface>` | One-off connect/disconnect of an ethernet port |
| `CMD VPN up <name>` / `down <name>` | NetworkManager VPN profile; `up` runs `vpn-up <name>` when it is on `PATH` (e.g. for an SSO login), otherwise activates the profile directly |
| `CMD VPN tailscale-up` / `tailscale-down` | `tailscale up --accept-routes=true` / `tailscale down` |

The server replies with `OK <type> <action>` on success or `ERROR <reason>` (e.g. `ERROR no active player`). Commands don't produce a direct state message; the resulting change arrives through the type's subscription. Slow commands (WiFi/VPN connections, Tailscale) only start the work: a later failure shows up in the stream's `error` field, and a command's own error also stays there until the next command of that type succeeds.

## Logs
Diagnostic messages go to stderr and are also appended to a log file shared by all running instances:
```
$XDG_STATE_HOME/system-info-provider/system-info-provider.log
```

Typically this resolves to `~/.local/state/system-info-provider/system-info-provider.log`. The log is only readable by its owner, since it names networks, VPNs and devices; `logs` replaces control characters so logged text cannot send escape sequences to the terminal. Each line is tagged with the mode of the process that wrote it, e.g. `[socket]`. When the file grows past 5 MB, it is moved to `system-info-provider.log.1` the next time an instance starts.

Print the log, or keep streaming new lines from running processes (like `tail -f`; stop with Ctrl+C):
```bash
./system-info-provider logs
./system-info-provider logs --follow   # or -f
```

## Output format
All messages are JSON objects of the form:
```json
{"type":"<data_type>","data":{...}}
```

In stdout mode, each update overwrites the previous line (carriage return). In socket mode, each update is newline-delimited.

### `system` payload
```json
{
  "type": "system",
  "data": {
    "time": "Mon 01 Jan 15:04:05",
    "cpu_per_core": [4.3, 9.1, 2.0, 7.5],
    "cpu_average": 5.7,
    "memory_used": 8589934592,
    "memory_total": 17179869184,
    "battery": {
      "percentage": 82,
      "state": "Discharging",
      "time_to_empty": 3.5,
      "time_to_full": 0
    },
    "network": {
      "interface": "wlan0",
      "ip_address": "192.168.1.20",
      "is_wifi": true,
      "ssid": "MyNetwork",
      "is_connected": true,
      "signal_strength": 74,
      "down_speed_kbps": 1024.5,
      "up_speed_kbps": 128.3,
      "bytes_sent": 104857600,
      "bytes_recv": 524288000,
      "vpn": {
        "is_connected": true,
        "name": "wg0",
        "interface": "wg0",
        "type": "wireguard"
      }
    }
  }
}
```

### `workspace` payload
```json
{
  "type": "workspace",
  "data": {
    "current_workspace": 2,
    "workspace_list": [1, 2, 3],
    "focused_monitor": "DP-1",
    "compositor": "hyprland"
  }
}
```

On niri, workspaces are per monitor: `current_workspace` and `workspace_list` hold the workspace indices (`idx`) on the focused monitor. The list contains the workspaces that have windows plus the active one, so niri's trailing empty workspace is left out.

`compositor` names the compositor the workspace numbers belong to (`hyprland`, `niri` or `mango`).

### `bluetooth` payload
```json
{
  "type": "bluetooth",
  "data": {
    "powered": true,
    "devices": {
      "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF": {
        "name": "My Headphones",
        "address": "AA:BB:CC:DD:EE:FF",
        "connected": true,
        "paired": true,
        "trusted": true,
        "adapter": "/org/bluez/hci0"
      }
    }
  }
}
```

### `brightness` payload
```json
{
  "type": "brightness",
  "data": {
    "current": 800,
    "maximum": 1200,
    "percentage": 0.667
  }
}
```

### `media` payload
```json
{
  "type": "media",
  "data": {
    "active": true,
    "player": "spotify",
    "status": "Playing",
    "title": "Song Title",
    "artist": "Artist A, Artist B",
    "album": "Album Name",
    "art_url": "https://i.scdn.co/image/...",
    "art_path": "/run/user/1000/system-info-provider/art/3f2a...",
    "length": 215.4,
    "position": 42.1,
    "position_updated": 1792419316539,
    "can_go_next": true,
    "can_go_previous": true,
    "can_play": true,
    "can_pause": true,
    "can_seek": true
  }
}
```

`art_path` is a local copy of the art: the file itself for `file://` URLs, a download in `$XDG_RUNTIME_DIR/system-info-provider/art` (or `~/.cache/system-info-provider/art` without `XDG_RUNTIME_DIR`) for remote ones (only the current track's art is kept). Since any program on the session bus can register a player, only files whose content is an image are reported, and downloads over 20 MB are discarded. It is missing until the download finished; the state is re-sent then.

When no player is available, `active` is `false`, the string fields (`player`, `status`, `title`, ...) and `position_updated` are omitted, and the numeric and `can_*` fields are `0`/`false`.

`length` and `position` are in seconds. Players do not signal position continuously, so `position` is only refreshed on play/pause, track changes, and seeks. `position_updated` is the Unix timestamp (ms) at which it was read; while `status` is `Playing`, clients can compute the current position as `position + (now - position_updated) / 1000`.

### `wifi` payload
```json
{
  "type": "wifi",
  "data": {
    "enabled": true,
    "scanning": false,
    "networks": [
      { "ssid": "Home", "signal": 82, "secured": true, "active": true, "saved": true }
    ],
    "error": "could not connect to Cafe"
  }
}
```
Networks are merged per SSID (hidden ones are left out) and sorted active first, then saved, then by signal. `secured` is `false` for open and OWE ("Enhanced Open") networks. `networks` is empty while WiFi is disabled.

### `wired` payload
```json
{
  "type": "wired",
  "data": {
    "profiles": [
      { "uuid": "1575...", "name": "Wired connection 1", "autoconnect": true, "metric": -1 }
    ],
    "devices": [
      { "name": "enp0s31f6", "state": "connected", "connection": "Wired connection 1" }
    ]
  }
}
```
`metric` is the profile's `ipv4.route-metric` (`-1` = NetworkManager's default). Device states use nmcli's names: `connected`, `disconnected`, `connecting`, `unavailable`, `unmanaged`, `deactivating`, `failed`.

### `vpn` payload
```json
{
  "type": "vpn",
  "data": {
    "connections": [
      { "name": "Office", "type": "vpn", "active": false, "state": "activating" }
    ],
    "tailscale": { "available": true, "running": true, "backend_state": "Running", "busy": false }
  }
}
```
`connections` holds NetworkManager's `vpn`, `wireguard` and `tun` profiles (except Tailscale's `tailscale0`). `state` is `activated`, `activating` (also while `vpn-up` runs), `deactivating` or `disconnected`. Tailscale is polled every 10 seconds and after each Tailscale command; `busy` is `true` while one runs.

## Notes
- Battery info is read from `/sys/class/power_supply/BAT0/uevent`.
- Network info uses the first active, non-virtual interface with an IPv4 address, preferring wired over Wi-Fi and interfaces with a live link.
- VPN detection covers WireGuard, OpenVPN, ProtonVPN, NordVPN, Mullvad, and PPTP (by interface name pattern and `/sys` inspection).
- With several MPRIS players, the one that is playing is reported; otherwise the most recently active one. `playerctld` is ignored since it only proxies other players. KDE Connect players are also ignored while their phone is not reachable, since KDE Connect keeps them registered for a while after the phone disconnects.

## Systemd
Example user service to run the socket server:
```ini
[Unit]
Description=System Info Provider
After=network.target

[Service]
ExecStart=%h/bin/system-info-provider socket
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
```

If you installed the binary elsewhere, adjust `ExecStart` to the correct path.
