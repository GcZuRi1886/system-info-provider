package types

// WifiNetwork is one SSID, merged over all access points broadcasting it
type WifiNetwork struct {
	SSID    string `json:"ssid"`
	Signal  int    `json:"signal"`  // 0–100, strongest access point (or the active one)
	Secured bool   `json:"secured"` // needs credentials (OWE "Enhanced Open" counts as open)
	Active  bool   `json:"active"`
	Saved   bool   `json:"saved"` // a saved NetworkManager profile exists for the SSID
}

// WifiInfo is the payload of the "wifi" stream
type WifiInfo struct {
	Enabled  bool          `json:"enabled"`
	Scanning bool          `json:"scanning"`
	Networks []WifiNetwork `json:"networks"` // active first, then saved, then by signal
	Error    string        `json:"error,omitempty"`
}

// WiredProfile is a saved NetworkManager ethernet profile
type WiredProfile struct {
	UUID        string `json:"uuid"`
	Name        string `json:"name"`
	Autoconnect bool   `json:"autoconnect"`
	Metric      int    `json:"metric"` // ipv4.route-metric, -1 = NetworkManager default
}

// WiredDevice is an ethernet interface
type WiredDevice struct {
	Name       string `json:"name"`
	State      string `json:"state"` // nmcli's names: connected, disconnected, unavailable, ...
	Connection string `json:"connection,omitempty"`
}

// WiredInfo is the payload of the "wired" stream
type WiredInfo struct {
	Profiles []WiredProfile `json:"profiles"`
	Devices  []WiredDevice  `json:"devices"`
	Error    string         `json:"error,omitempty"`
}

// VPNConnection is a saved NetworkManager VPN / WireGuard profile
type VPNConnection struct {
	Name   string `json:"name"`
	Type   string `json:"type"` // vpn, wireguard, tun
	Active bool   `json:"active"`
	State  string `json:"state"` // activated, activating, deactivating, disconnected
}

// TailscaleInfo describes the local Tailscale client
type TailscaleInfo struct {
	Available    bool   `json:"available"` // tailscale CLI found
	Running      bool   `json:"running"`
	BackendState string `json:"backend_state,omitempty"`
	Busy         bool   `json:"busy"` // tailscale up/down in progress
}

// VPNListInfo is the payload of the "vpn" stream
type VPNListInfo struct {
	Connections []VPNConnection `json:"connections"`
	Tailscale   TailscaleInfo   `json:"tailscale"`
	Error       string          `json:"error,omitempty"`
}
