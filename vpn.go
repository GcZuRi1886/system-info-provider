package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/GcZuRi1886/system-info-provider/types"
)

// The "vpn" stream combines NetworkManager's VPN profiles (nm.go) with the
// Tailscale client, which NetworkManager doesn't manage.

const (
	tailscalePollInterval = 10 * time.Second
	tailscaleCallTimeout  = 5 * time.Second
	// tailscale up/down may wait for the control server
	tailscaleCommandTimeout = 60 * time.Second
	// vpn-up (hosts/yoga/vpn.nix) may show an SSO login window
	vpnUpTimeout = 5 * time.Minute
)

var networkEmit struct {
	sync.Mutex
	fn func(dataType string, data any)
}

func setNetworkEmit(emit func(dataType string, data any)) {
	networkEmit.Lock()
	networkEmit.fn = emit
	networkEmit.Unlock()
}

var tailscale struct {
	sync.Mutex
	info    types.TailscaleInfo
	refresh chan struct{}
}

func init() {
	tailscale.refresh = make(chan struct{}, 1)
}

// publishVPN emits the combined VPN state
func publishVPN() {
	networkEmit.Lock()
	emit := networkEmit.fn
	networkEmit.Unlock()
	if emit == nil {
		return
	}

	info := &types.VPNListInfo{Connections: []types.VPNConnection{}}
	if m := nmInstance.Load(); m != nil {
		m.mu.Lock()
		if m.vpnConnections != nil {
			info.Connections = m.vpnConnections
		}
		info.Error = m.vpnErr
		m.mu.Unlock()
	}
	tailscale.Lock()
	info.Tailscale = tailscale.info
	tailscale.Unlock()

	emitIfChanged(emit, "vpn", info)
}

// ----- Tailscale -----

func listenForTailscaleChanges(emit func(dataType string, data any)) {
	setNetworkEmit(emit)
	ticker := time.NewTicker(tailscalePollInterval)
	defer ticker.Stop()
	for {
		updateTailscaleStatus()
		select {
		case <-ticker.C:
		case <-tailscale.refresh:
		}
	}
}

func requestTailscaleRefresh() {
	select {
	case tailscale.refresh <- struct{}{}:
	default:
	}
}

func updateTailscaleStatus() {
	status := types.TailscaleInfo{}
	if _, err := exec.LookPath("tailscale"); err == nil {
		status.Available = true
		ctx, cancel := context.WithTimeout(context.Background(), tailscaleCallTimeout)
		// Exits non-zero when stopped but still prints the JSON
		out, _ := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
		cancel()
		var parsed struct {
			BackendState string `json:"BackendState"`
		}
		if json.Unmarshal(out, &parsed) == nil {
			status.BackendState = parsed.BackendState
			status.Running = parsed.BackendState == "Running"
		}
	}

	tailscale.Lock()
	status.Busy = tailscale.info.Busy
	tailscale.info = status
	tailscale.Unlock()
	publishVPN()
}

func setTailscaleBusy(busy bool) {
	tailscale.Lock()
	tailscale.info.Busy = busy
	tailscale.Unlock()
	publishVPN()
}

// ----- Commands -----

func handleVPNCommand(action, arg string) error {
	m, nmErr := getNM()
	setVPNError := func(err error) {
		if m != nil {
			m.setError("vpn", err)
		}
	}

	switch action {
	case "tailscale-up", "tailscale-down":
		if err := requireNoArg(action, arg); err != nil {
			return err
		}
		if _, err := exec.LookPath("tailscale"); err != nil {
			return errors.New("tailscale not installed")
		}
		args := []string{"up", "--accept-routes=true"}
		if action == "tailscale-down" {
			args = []string{"down"}
		}
		setVPNError(nil)
		setTailscaleBusy(true)
		go func() {
			err := runWithTimeout(tailscaleCommandTimeout, "tailscale", args...)
			setTailscaleBusy(false)
			setVPNError(err)
			requestTailscaleRefresh()
		}()
		return nil

	case "up", "down":
		if err := requireArg(action, arg); err != nil {
			return err
		}
		if nmErr != nil {
			return nmErr
		}
		err := m.vpnCommand(action, arg)
		m.setError("vpn", err)
		return err
	}
	return fmt.Errorf("unknown vpn action %q", action)
}

func (m *nmManager) vpnCommand(action, name string) error {
	snap, err := m.snapshot()
	if err != nil {
		return err
	}
	var profile *nmProfile
	for i, p := range snap.profiles {
		if isVPNProfile(p) && p.id() == name {
			profile = &snap.profiles[i]
			break
		}
	}
	if profile == nil {
		return fmt.Errorf("no VPN connection %q", name)
	}

	if action == "down" {
		for _, a := range snap.active {
			if a.uuid == profile.uuid() {
				return m.deactivate(a.path)
			}
		}
		return nil
	}

	// vpn-up runs the OpenConnect SSO login itself and falls back to
	// `nmcli connection up` for every other VPN type
	if _, err := exec.LookPath("vpn-up"); err == nil {
		m.mu.Lock()
		if m.vpnPending[name] {
			m.mu.Unlock()
			return errors.New("already connecting")
		}
		m.vpnPending[name] = true
		m.mu.Unlock()
		m.requestRebuild()

		go func() {
			err := runWithTimeout(vpnUpTimeout, "vpn-up", name)
			m.mu.Lock()
			delete(m.vpnPending, name)
			m.mu.Unlock()
			m.setError("vpn", err)
		}()
		return nil
	}

	active, err := m.activate(profile.path, nmNoObject, nmNoObject)
	if err != nil {
		return err
	}
	go m.watchActivation("vpn", name, active, profile.path, false)
	return nil
}

// runWithTimeout runs a command and turns a failure into an error carrying
// the last line it printed to stderr
func runWithTimeout(timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		if msg == "" {
			msg = err.Error()
		}
		log.Printf("%s %s: %s", name, strings.Join(args, " "), msg)
		return fmt.Errorf("%s: %s", name, msg)
	}
	return nil
}
