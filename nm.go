package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GcZuRi1886/system-info-provider/types"
	"github.com/godbus/dbus/v5"
)

// NetworkManager over D-Bus: emits the "wifi", "wired" and "vpn" streams and
// runs the WIFI / WIRED / VPN commands.

const (
	nmService       = "org.freedesktop.NetworkManager"
	nmPath          = dbus.ObjectPath("/org/freedesktop/NetworkManager")
	nmSettingsPath  = dbus.ObjectPath("/org/freedesktop/NetworkManager/Settings")
	nmIface         = "org.freedesktop.NetworkManager"
	nmDeviceIface   = nmIface + ".Device"
	nmWirelessIface = nmIface + ".Device.Wireless"
	nmAPIface       = nmIface + ".AccessPoint"
	nmActiveIface   = nmIface + ".Connection.Active"
	nmSettingsIface = nmIface + ".Settings"
	nmConnIface     = nmIface + ".Settings.Connection"
	nmNoObject      = dbus.ObjectPath("/")

	nmCallTimeout = 10 * time.Second
	// Signals come in bursts (scans, activation steps); rebuild once per burst
	nmDebounce    = 300 * time.Millisecond
	nmMinInterval = time.Second
	nmScanTimeout = 15 * time.Second
	// How long a connection attempt is followed to report failures
	nmActivationWatch = 2 * time.Minute

	nmDeviceTypeEthernet = 1
	nmDeviceTypeWifi     = 2

	nmDeviceStateDisconnected = 30
	nmDeviceStateActivated    = 100

	nmActiveStateActivating   = 1
	nmActiveStateActivated    = 2
	nmActiveStateDeactivating = 3
	nmActiveStateDeactivated  = 4

	// NM_802_11_AP_SEC_KEY_MGMT_* bits of WpaFlags / RsnFlags
	nmKeyMgmtMask = 0x3f00
	nmKeyMgmtOWE  = 0x0800 | 0x1000
	nmAPFlagPriv  = 0x1

	// NetworkManager's default WiFi route metric is 600; ethernet profiles get
	// these with "prefer-wifi on" so WiFi carries the traffic
	nmDeprioritizedMetric      = 2000
	nmDeprioritizedDNSPriority = 200
)

type nmSettings = map[string]map[string]dbus.Variant

type nmDevice struct {
	path             dbus.ObjectPath
	iface            string
	deviceType       uint32
	state            uint32
	activeConnection dbus.ObjectPath
	// WiFi only
	activeAP dbus.ObjectPath
	lastScan int64
	aps      []nmAccessPoint
}

type nmAccessPoint struct {
	path     dbus.ObjectPath
	ssid     string
	strength int
	secured  bool
}

type nmActive struct {
	path  dbus.ObjectPath
	conn  dbus.ObjectPath
	uuid  string
	id    string
	state uint32
}

type nmProfile struct {
	path     dbus.ObjectPath
	settings nmSettings
}

func (p nmProfile) str(setting, key string) string {
	v, _ := p.settings[setting][key].Value().(string)
	return v
}

func (p nmProfile) connType() string { return p.str("connection", "type") }
func (p nmProfile) id() string       { return p.str("connection", "id") }
func (p nmProfile) uuid() string     { return p.str("connection", "uuid") }

// nmSnapshot is NetworkManager's state as read in one rebuild
type nmSnapshot struct {
	wirelessEnabled bool
	devices         []nmDevice
	active          []nmActive
	profiles        []nmProfile
}

type nmManager struct {
	conn *dbus.Conn
	emit func(dataType string, data any)

	rebuild chan struct{}

	mu       sync.Mutex
	settings map[dbus.ObjectPath]nmSettings // GetSettings cache, cleared on settings signals
	last     *nmSnapshot
	wifiErr  string
	wiredErr string
	vpnErr   string
	// Scan requested and not finished yet: LastScan still at baseline
	scanPending  bool
	scanBaseline int64
	scanStarted  time.Time
	// VPN profiles whose "vpn-up" (login) is still running
	vpnPending map[string]bool
	// VPN profiles as of the last rebuild, combined with Tailscale in publishVPN
	vpnConnections []types.VPNConnection
}

var nmInstance atomic.Pointer[nmManager]

func getNM() (*nmManager, error) {
	m := nmInstance.Load()
	if m == nil {
		return nil, errors.New("NetworkManager not available")
	}
	return m, nil
}

func listenForNetworkManagerChanges(emit func(dataType string, data any)) {
	setNetworkEmit(emit)

	// Own connection: signals on a shared one would reach other listeners too
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		log.Printf("NetworkManager: failed to connect to system bus: %v", err)
		return
	}
	defer conn.Close()

	rules := []string{
		"type='signal',sender='" + nmService + "'",
		"type='signal',sender='org.freedesktop.DBus',interface='org.freedesktop.DBus',member='NameOwnerChanged',arg0='" + nmService + "'",
	}
	for _, rule := range rules {
		if call := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, rule); call.Err != nil {
			log.Printf("NetworkManager: failed to add D-Bus match: %v", call.Err)
			return
		}
	}
	signals := make(chan *dbus.Signal, 64)
	conn.Signal(signals)

	m := &nmManager{
		conn:       conn,
		emit:       emit,
		rebuild:    make(chan struct{}, 1),
		settings:   map[dbus.ObjectPath]nmSettings{},
		vpnPending: map[string]bool{},
	}
	nmInstance.Store(m)
	defer nmInstance.Store(nil)

	go m.rebuildLoop()
	m.requestRebuild()

	for sig := range signals {
		if strings.HasPrefix(sig.Name, nmSettingsIface) ||
			sig.Name == "org.freedesktop.DBus.NameOwnerChanged" {
			m.mu.Lock()
			m.settings = map[dbus.ObjectPath]nmSettings{}
			m.mu.Unlock()
		}
		m.requestRebuild()
	}
	log.Println("NetworkManager: signal channel closed")
}

func (m *nmManager) requestRebuild() {
	select {
	case m.rebuild <- struct{}{}:
	default:
	}
}

func (m *nmManager) rebuildLoop() {
	var lastRun time.Time
	for range m.rebuild {
		wait := nmDebounce
		if since := time.Since(lastRun); since+wait < nmMinInterval {
			wait = nmMinInterval - since
		}
		time.Sleep(wait)
		// Requests made while waiting are covered by this run
		select {
		case <-m.rebuild:
		default:
		}
		lastRun = time.Now()

		snap, err := m.readSnapshot()
		if err != nil {
			log.Printf("NetworkManager: %v", err)
			continue
		}
		m.publish(snap)
	}
}

// ----- Reading state -----

func (m *nmManager) obj(path dbus.ObjectPath) dbus.BusObject {
	return m.conn.Object(nmService, path)
}

func (m *nmManager) call(path dbus.ObjectPath, method string, args ...any) *dbus.Call {
	ctx, cancel := context.WithTimeout(context.Background(), nmCallTimeout)
	defer cancel()
	return m.obj(path).CallWithContext(ctx, method, 0, args...)
}

func (m *nmManager) getAll(path dbus.ObjectPath, iface string) (map[string]dbus.Variant, error) {
	var props map[string]dbus.Variant
	err := m.call(path, "org.freedesktop.DBus.Properties.GetAll", iface).Store(&props)
	return props, err
}

func (m *nmManager) getSettings(path dbus.ObjectPath, useCache bool) (nmSettings, error) {
	if useCache {
		m.mu.Lock()
		cached, ok := m.settings[path]
		m.mu.Unlock()
		if ok {
			return cached, nil
		}
	}
	var s nmSettings
	if err := m.call(path, nmConnIface+".GetSettings").Store(&s); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.settings[path] = s
	m.mu.Unlock()
	return s, nil
}

func (m *nmManager) readSnapshot() (*nmSnapshot, error) {
	props, err := m.getAll(nmPath, nmIface)
	if err != nil {
		return nil, fmt.Errorf("reading NetworkManager state: %w", err)
	}
	snap := &nmSnapshot{wirelessEnabled: vBool(props, "WirelessEnabled")}

	for _, path := range vPaths(props, "ActiveConnections") {
		ap, err := m.getAll(path, nmActiveIface)
		if err != nil {
			continue // went away meanwhile
		}
		snap.active = append(snap.active, nmActive{
			path:  path,
			conn:  vPath(ap, "Connection"),
			uuid:  vString(ap, "Uuid"),
			id:    vString(ap, "Id"),
			state: vUint32(ap, "State"),
		})
	}

	for _, path := range vPaths(props, "Devices") {
		dp, err := m.getAll(path, nmDeviceIface)
		if err != nil {
			continue
		}
		dev := nmDevice{
			path:             path,
			iface:            vString(dp, "Interface"),
			deviceType:       vUint32(dp, "DeviceType"),
			state:            vUint32(dp, "State"),
			activeConnection: vPath(dp, "ActiveConnection"),
		}
		if dev.deviceType == nmDeviceTypeWifi {
			if wp, err := m.getAll(path, nmWirelessIface); err == nil {
				dev.activeAP = vPath(wp, "ActiveAccessPoint")
				dev.lastScan = vInt64(wp, "LastScan")
				for _, apPath := range vPaths(wp, "AccessPoints") {
					if ap, ok := m.readAP(apPath); ok {
						dev.aps = append(dev.aps, ap)
					}
				}
			}
		}
		snap.devices = append(snap.devices, dev)
	}

	var connPaths []dbus.ObjectPath
	if err := m.call(nmSettingsPath, nmSettingsIface+".ListConnections").Store(&connPaths); err != nil {
		return nil, fmt.Errorf("listing connections: %w", err)
	}
	for _, path := range connPaths {
		s, err := m.getSettings(path, true)
		if err != nil {
			continue
		}
		snap.profiles = append(snap.profiles, nmProfile{path: path, settings: s})
	}
	return snap, nil
}

func (m *nmManager) readAP(path dbus.ObjectPath) (nmAccessPoint, bool) {
	p, err := m.getAll(path, nmAPIface)
	if err != nil {
		return nmAccessPoint{}, false
	}
	ssid, _ := p["Ssid"].Value().([]byte)
	strength, _ := p["Strength"].Value().(byte)
	flags, wpa, rsn := vUint32(p, "Flags"), vUint32(p, "WpaFlags"), vUint32(p, "RsnFlags")

	// Any key management other than OWE ("Enhanced Open") needs credentials;
	// without key management, the privacy flag means WEP
	secured := flags&nmAPFlagPriv != 0
	if keyMgmt := (wpa | rsn) & nmKeyMgmtMask; keyMgmt != 0 {
		secured = keyMgmt&^nmKeyMgmtOWE != 0
	}
	return nmAccessPoint{path: path, ssid: string(ssid), strength: int(strength), secured: secured}, true
}

// ----- Building the payloads -----

func (m *nmManager) publish(snap *nmSnapshot) {
	m.mu.Lock()
	m.last = snap
	wifi := m.buildWifi(snap)
	wired := m.buildWired(snap)
	m.vpnConnections = m.buildVPNConnections(snap)
	m.mu.Unlock()

	emitIfChanged(m.emit, "wifi", wifi)
	emitIfChanged(m.emit, "wired", wired)
	publishVPN()
}

// buildWifi needs m.mu held
func (m *nmManager) buildWifi(snap *nmSnapshot) *types.WifiInfo {
	info := &types.WifiInfo{Enabled: snap.wirelessEnabled, Networks: []types.WifiNetwork{}, Error: m.wifiErr}

	var maxScan int64
	for _, d := range snap.devices {
		if d.deviceType == nmDeviceTypeWifi && d.lastScan > maxScan {
			maxScan = d.lastScan
		}
	}
	if m.scanPending && (maxScan > m.scanBaseline || time.Since(m.scanStarted) > nmScanTimeout) {
		m.scanPending = false
	}
	info.Scanning = m.scanPending && snap.wirelessEnabled

	if !snap.wirelessEnabled {
		return info
	}

	saved := map[string]bool{}
	for _, p := range snap.profiles {
		if p.connType() == "802-11-wireless" {
			if ssid, ok := p.settings["802-11-wireless"]["ssid"].Value().([]byte); ok {
				saved[string(ssid)] = true
			}
		}
	}

	bySSID := map[string]*types.WifiNetwork{}
	var order []string
	for _, d := range snap.devices {
		if d.deviceType != nmDeviceTypeWifi {
			continue
		}
		for _, ap := range d.aps {
			if ap.ssid == "" {
				continue // hidden network
			}
			active := ap.path == d.activeAP && d.activeAP != nmNoObject
			n, ok := bySSID[ap.ssid]
			if !ok {
				n = &types.WifiNetwork{SSID: ap.ssid, Signal: ap.strength, Secured: ap.secured, Active: active, Saved: saved[ap.ssid]}
				bySSID[ap.ssid] = n
				order = append(order, ap.ssid)
				continue
			}
			// The same SSID shows up once per access point; merge them
			switch {
			case active:
				n.Active, n.Signal = true, ap.strength
			case !n.Active && ap.strength > n.Signal:
				n.Signal = ap.strength
			}
			n.Secured = n.Secured || ap.secured
		}
	}
	for _, ssid := range order {
		info.Networks = append(info.Networks, *bySSID[ssid])
	}
	sort.SliceStable(info.Networks, func(i, j int) bool {
		a, b := info.Networks[i], info.Networks[j]
		if a.Active != b.Active {
			return a.Active
		}
		if a.Saved != b.Saved {
			return a.Saved
		}
		return a.Signal > b.Signal
	})
	return info
}

// buildWired needs m.mu held
func (m *nmManager) buildWired(snap *nmSnapshot) *types.WiredInfo {
	info := &types.WiredInfo{Profiles: []types.WiredProfile{}, Devices: []types.WiredDevice{}, Error: m.wiredErr}

	for _, p := range snap.profiles {
		if p.connType() != "802-3-ethernet" {
			continue
		}
		autoconnect := true // NetworkManager's default when unset
		if v, ok := p.settings["connection"]["autoconnect"].Value().(bool); ok {
			autoconnect = v
		}
		metric := -1
		if v, ok := p.settings["ipv4"]["route-metric"].Value().(int64); ok {
			metric = int(v)
		}
		info.Profiles = append(info.Profiles, types.WiredProfile{UUID: p.uuid(), Name: p.id(), Autoconnect: autoconnect, Metric: metric})
	}

	activeName := map[dbus.ObjectPath]string{}
	for _, a := range snap.active {
		activeName[a.path] = a.id
	}
	for _, d := range snap.devices {
		if d.deviceType != nmDeviceTypeEthernet {
			continue
		}
		info.Devices = append(info.Devices, types.WiredDevice{
			Name:       d.iface,
			State:      nmDeviceStateName(d.state),
			Connection: activeName[d.activeConnection],
		})
	}
	sort.Slice(info.Devices, func(i, j int) bool { return info.Devices[i].Name < info.Devices[j].Name })
	return info
}

func isVPNProfile(p nmProfile) bool {
	switch p.connType() {
	case "vpn", "wireguard":
		return true
	case "tun":
		// Tailscale's interface is listed separately
		return p.id() != "tailscale0"
	}
	return false
}

// buildVPNConnections needs m.mu held
func (m *nmManager) buildVPNConnections(snap *nmSnapshot) []types.VPNConnection {
	activeByUUID := map[string]nmActive{}
	for _, a := range snap.active {
		activeByUUID[a.uuid] = a
	}
	list := []types.VPNConnection{}
	for _, p := range snap.profiles {
		if !isVPNProfile(p) {
			continue
		}
		c := types.VPNConnection{Name: p.id(), Type: p.connType(), State: "disconnected"}
		if a, ok := activeByUUID[p.uuid()]; ok {
			switch a.state {
			case nmActiveStateActivating:
				c.State = "activating"
			case nmActiveStateActivated:
				c.State, c.Active = "activated", true
			case nmActiveStateDeactivating:
				c.State = "deactivating"
			}
		}
		if m.vpnPending[c.Name] && !c.Active {
			c.State = "activating"
		}
		list = append(list, c)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list
}

func nmDeviceStateName(state uint32) string {
	switch {
	case state == 10:
		return "unmanaged"
	case state == 20:
		return "unavailable"
	case state == nmDeviceStateDisconnected:
		return "disconnected"
	case state >= 40 && state < nmDeviceStateActivated:
		return "connecting"
	case state == nmDeviceStateActivated:
		return "connected"
	case state == 110:
		return "deactivating"
	case state == 120:
		return "failed"
	}
	return "unknown"
}

// ----- Commands -----

// snapshot returns the last state read, reading it now if there is none yet
func (m *nmManager) snapshot() (*nmSnapshot, error) {
	m.mu.Lock()
	snap := m.last
	m.mu.Unlock()
	if snap != nil {
		return snap, nil
	}
	return m.readSnapshot()
}

// setError stores a command error for one of the streams ("" clears it)
func (m *nmManager) setError(stream string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	m.mu.Lock()
	switch stream {
	case "wifi":
		m.wifiErr = msg
	case "wired":
		m.wiredErr = msg
	case "vpn":
		m.vpnErr = msg
	}
	m.mu.Unlock()
	m.requestRebuild()
}

func (m *nmManager) activate(conn, device, specific dbus.ObjectPath) (dbus.ObjectPath, error) {
	var active dbus.ObjectPath
	err := m.call(nmPath, nmIface+".ActivateConnection", conn, device, specific).Store(&active)
	return active, err
}

func (m *nmManager) deactivate(active dbus.ObjectPath) error {
	return m.call(nmPath, nmIface+".DeactivateConnection", active).Err
}

func (m *nmManager) disconnectDevice(device dbus.ObjectPath) error {
	return m.call(device, nmDeviceIface+".Disconnect").Err
}

// watchActivation follows an activation and reports a failure on the stream.
// With cleanup set, the profile is deleted again when it never came up (a new
// profile created by the attempt, like `nmcli device wifi connect` does).
func (m *nmManager) watchActivation(stream, name string, active, profile dbus.ObjectPath, cleanup bool) {
	deadline := time.Now().Add(nmActivationWatch)
	for time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
		var v dbus.Variant
		err := m.call(active, "org.freedesktop.DBus.Properties.Get", nmActiveIface, "State").Store(&v)
		state, _ := v.Value().(uint32)
		if err == nil && state == nmActiveStateActivated {
			return
		}
		if err != nil || state == nmActiveStateDeactivated {
			// The active connection object disappears once deactivated
			if cleanup {
				if err := m.call(profile, nmConnIface+".Delete").Err; err != nil {
					log.Printf("NetworkManager: could not remove failed profile %s: %v", profile, err)
				}
			}
			m.setError(stream, fmt.Errorf("could not connect to %s", name))
			return
		}
	}
}

func handleWifiCommand(action, arg string) error {
	m, err := getNM()
	if err != nil {
		return err
	}
	err = m.wifiCommand(action, arg)
	if action != "scan" {
		m.setError("wifi", err)
	}
	return err
}

func (m *nmManager) wifiCommand(action, arg string) error {
	switch action {
	case "enable", "disable":
		if err := requireNoArg(action, arg); err != nil {
			return err
		}
		return m.call(nmPath, "org.freedesktop.DBus.Properties.Set", nmIface, "WirelessEnabled", dbus.MakeVariant(action == "enable")).Err
	case "scan":
		if err := requireNoArg(action, arg); err != nil {
			return err
		}
		return m.scan()
	case "connect":
		if err := requireArg(action, arg); err != nil {
			return err
		}
		return m.connectWifi(arg)
	case "disconnect":
		if err := requireNoArg(action, arg); err != nil {
			return err
		}
		snap, err := m.snapshot()
		if err != nil {
			return err
		}
		for _, d := range snap.devices {
			if d.deviceType == nmDeviceTypeWifi && d.activeConnection != nmNoObject && d.activeConnection != "" {
				if err := m.disconnectDevice(d.path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return fmt.Errorf("unknown wifi action %q", action)
}

func (m *nmManager) scan() error {
	snap, err := m.snapshot()
	if err != nil {
		return err
	}
	var baseline int64
	var devices []dbus.ObjectPath
	for _, d := range snap.devices {
		if d.deviceType == nmDeviceTypeWifi {
			devices = append(devices, d.path)
			baseline = max(baseline, d.lastScan)
		}
	}
	if len(devices) == 0 {
		return errors.New("no WiFi device")
	}

	var lastErr error
	started := false
	for _, dev := range devices {
		// Fails while a scan runs or right after one; the results still come in
		if err := m.call(dev, nmWirelessIface+".RequestScan", map[string]dbus.Variant{}).Err; err != nil {
			lastErr = err
			continue
		}
		started = true
	}
	if !started {
		return lastErr
	}

	m.mu.Lock()
	m.scanPending, m.scanBaseline, m.scanStarted = true, baseline, time.Now()
	m.mu.Unlock()
	m.requestRebuild()
	// Clears the flag if no scan result ever arrives
	time.AfterFunc(nmScanTimeout+time.Second, m.requestRebuild)
	return nil
}

func (m *nmManager) connectWifi(ssid string) error {
	snap, err := m.snapshot()
	if err != nil {
		return err
	}

	// Prefer the device that sees the SSID, with its strongest access point
	var device, ap dbus.ObjectPath
	bestStrength := -1
	for _, d := range snap.devices {
		if d.deviceType != nmDeviceTypeWifi {
			continue
		}
		if device == "" {
			device = d.path
		}
		for _, a := range d.aps {
			if a.ssid == ssid && a.strength > bestStrength {
				device, ap, bestStrength = d.path, a.path, a.strength
			}
		}
	}
	if device == "" {
		return errors.New("no WiFi device")
	}

	for _, p := range snap.profiles {
		if p.connType() != "802-11-wireless" {
			continue
		}
		if s, ok := p.settings["802-11-wireless"]["ssid"].Value().([]byte); ok && string(s) == ssid {
			active, err := m.activate(p.path, device, nmNoObject)
			if err != nil {
				return err
			}
			go m.watchActivation("wifi", ssid, active, p.path, false)
			return nil
		}
	}

	if ap == "" {
		return fmt.Errorf("network %q not found", ssid)
	}
	// NetworkManager fills in the profile from the access point and asks a
	// secret agent for the password of secured networks
	var profile, active dbus.ObjectPath
	call := m.call(nmPath, nmIface+".AddAndActivateConnection", nmSettings{}, device, ap)
	if call.Err != nil {
		return call.Err
	}
	if err := call.Store(&profile, &active); err != nil {
		return err
	}
	go m.watchActivation("wifi", ssid, active, profile, true)
	return nil
}

func handleWiredCommand(action, arg string) error {
	m, err := getNM()
	if err != nil {
		return err
	}
	err = m.wiredCommand(action, arg)
	m.setError("wired", err)
	return err
}

func parseOnOff(action, arg string) (bool, error) {
	switch arg {
	case "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, fmt.Errorf("%s takes on or off", action)
}

func (m *nmManager) wiredCommand(action, arg string) error {
	snap, err := m.snapshot()
	if err != nil {
		return err
	}

	switch action {
	case "autoconnect":
		enabled, err := parseOnOff(action, arg)
		if err != nil {
			return err
		}
		uuids := map[string]bool{}
		err = m.updateEthernetProfiles(snap, func(s nmSettings) {
			s["connection"]["autoconnect"] = dbus.MakeVariant(enabled)
			uuids[nmProfile{settings: s}.uuid()] = true
		})
		if err != nil {
			return err
		}
		if enabled {
			// Bring up idle ports now instead of waiting for a replug
			for _, d := range snap.devices {
				if d.deviceType == nmDeviceTypeEthernet && d.state == nmDeviceStateDisconnected {
					if _, err := m.activate(nmNoObject, d.path, nmNoObject); err != nil {
						log.Printf("NetworkManager: connecting %s: %v", d.iface, err)
					}
				}
			}
		} else {
			for _, a := range snap.active {
				if uuids[a.uuid] {
					if err := m.deactivate(a.path); err != nil {
						log.Printf("NetworkManager: disconnecting %s: %v", a.id, err)
					}
				}
			}
		}
		return nil

	case "prefer-wifi":
		enabled, err := parseOnOff(action, arg)
		if err != nil {
			return err
		}
		metric, dns := int64(-1), int32(0)
		if enabled {
			metric, dns = nmDeprioritizedMetric, nmDeprioritizedDNSPriority
		}
		err = m.updateEthernetProfiles(snap, func(s nmSettings) {
			for _, ip := range []string{"ipv4", "ipv6"} {
				if s[ip] == nil {
					s[ip] = map[string]dbus.Variant{}
				}
				s[ip]["route-metric"] = dbus.MakeVariant(metric)
				s[ip]["dns-priority"] = dbus.MakeVariant(dns)
			}
		})
		if err != nil {
			return err
		}
		// Apply to connected ports without dropping the link
		for _, d := range snap.devices {
			if d.deviceType == nmDeviceTypeEthernet && d.state == nmDeviceStateActivated {
				if err := m.call(d.path, nmDeviceIface+".Reapply", nmSettings{}, uint64(0), uint32(0)).Err; err != nil {
					log.Printf("NetworkManager: reapplying %s: %v", d.iface, err)
				}
			}
		}
		return nil

	case "connect", "disconnect":
		if err := requireArg(action, arg); err != nil {
			return err
		}
		for _, d := range snap.devices {
			if d.deviceType != nmDeviceTypeEthernet || d.iface != arg {
				continue
			}
			if action == "connect" {
				_, err := m.activate(nmNoObject, d.path, nmNoObject)
				return err
			}
			return m.disconnectDevice(d.path)
		}
		return fmt.Errorf("no ethernet device %q", arg)
	}
	return fmt.Errorf("unknown wired action %q", action)
}

// updateEthernetProfiles applies change to every saved ethernet profile and
// saves it, like `nmcli connection modify`
func (m *nmManager) updateEthernetProfiles(snap *nmSnapshot, change func(nmSettings)) error {
	found := false
	for _, p := range snap.profiles {
		if p.connType() != "802-3-ethernet" {
			continue
		}
		found = true
		// Fresh copy: the cached one is shared with the last snapshot
		s, err := m.getSettings(p.path, false)
		if err != nil {
			return err
		}
		s = copySettings(s)
		dropDeprecatedIPKeys(s)
		change(s)
		if err := m.call(p.path, nmConnIface+".Update", s).Err; err != nil {
			return fmt.Errorf("updating %s: %w", p.id(), err)
		}
	}
	if !found {
		return errors.New("no ethernet profiles")
	}
	return nil
}

func copySettings(s nmSettings) nmSettings {
	out := make(nmSettings, len(s))
	for name, setting := range s {
		inner := make(map[string]dbus.Variant, len(setting))
		for k, v := range setting {
			inner[k] = v
		}
		out[name] = inner
	}
	return out
}

// GetSettings returns both the deprecated address/route arrays and their
// replacements; sending both back is ambiguous, so keep only the new ones
func dropDeprecatedIPKeys(s nmSettings) {
	for _, ip := range []string{"ipv4", "ipv6"} {
		setting := s[ip]
		if setting == nil {
			continue
		}
		if _, ok := setting["address-data"]; ok {
			delete(setting, "addresses")
		}
		if _, ok := setting["route-data"]; ok {
			delete(setting, "routes")
		}
	}
}

// ----- D-Bus variant helpers -----

func vString(p map[string]dbus.Variant, key string) string {
	v, _ := p[key].Value().(string)
	return v
}

func vBool(p map[string]dbus.Variant, key string) bool {
	v, _ := p[key].Value().(bool)
	return v
}

func vUint32(p map[string]dbus.Variant, key string) uint32 {
	v, _ := p[key].Value().(uint32)
	return v
}

func vInt64(p map[string]dbus.Variant, key string) int64 {
	v, _ := p[key].Value().(int64)
	return v
}

func vPath(p map[string]dbus.Variant, key string) dbus.ObjectPath {
	v, _ := p[key].Value().(dbus.ObjectPath)
	return v
}

func vPaths(p map[string]dbus.Variant, key string) []dbus.ObjectPath {
	v, _ := p[key].Value().([]dbus.ObjectPath)
	return v
}
