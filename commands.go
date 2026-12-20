package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// commandHandler runs one "CMD <TYPE> <action> [arg]" request. Long-running
// work (e.g. a VPN login) should be started in the background: the result is
// reported through the type's state stream, not through the reply.
type commandHandler func(action, arg string) error

var commandHandlers = map[string]commandHandler{
	"MEDIA":      sendMediaCommand,
	"WORKSPACE":  handleWorkspaceCommand,
	"BRIGHTNESS": handleBrightnessCommand,
	"POWER":      handlePowerCommand,
	"WIFI":       handleWifiCommand,
	"WIRED":      handleWiredCommand,
	"VPN":        handleVPNCommand,
}

// handleCommand runs a "CMD <TYPE> <action> [arg]" line and returns the reply.
// Everything after the action is the argument, taken verbatim, so it may
// contain spaces, also leading or trailing ones (SSIDs, connection names).
func handleCommand(line string) string {
	target, action, arg, ok := parseCommand(line)
	if !ok {
		return "ERROR usage: CMD <type> <action> [arg]"
	}

	handler, ok := commandHandlers[target]
	if !ok {
		return "ERROR unknown command target"
	}
	if err := handler(action, arg); err != nil {
		return "ERROR " + err.Error()
	}
	return "OK " + strings.ToLower(target) + " " + action
}

// parseCommand splits "CMD <TYPE> <action> [arg]". Only the line ending is
// removed from the argument: an SSID like "Smartnet-25 " must keep its space.
func parseCommand(line string) (target, action, arg string, ok bool) {
	line = strings.TrimLeft(strings.TrimRight(line, "\r\n"), " \t")
	parts := strings.SplitN(line, " ", 4)
	if len(parts) < 3 || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	target, action = strings.ToUpper(parts[1]), strings.ToLower(parts[2])
	if len(parts) == 4 {
		arg = parts[3]
	}
	return target, action, arg, true
}

func requireNoArg(action, arg string) error {
	if arg != "" {
		return fmt.Errorf("%s takes no argument", action)
	}
	return nil
}

func requireArg(action, arg string) error {
	if arg == "" {
		return fmt.Errorf("%s needs an argument", action)
	}
	return nil
}

// ----- WORKSPACE -----

func handleWorkspaceCommand(action, arg string) error {
	switch action {
	case "switch":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 {
			return fmt.Errorf("invalid workspace %q", arg)
		}
		provider := getWorkspaceProvider()
		if provider == nil {
			return errors.New("no supported compositor")
		}
		return provider.SwitchWorkspace(n)
	}
	return fmt.Errorf("unknown workspace action %q", action)
}

// ----- BRIGHTNESS -----

func handleBrightnessCommand(action, arg string) error {
	switch action {
	case "set":
		pct, err := strconv.ParseFloat(strings.TrimSuffix(arg, "%"), 64)
		// Written so NaN fails too: every comparison with NaN is false
		if err != nil || !(pct >= 0 && pct <= 100) {
			return fmt.Errorf("invalid brightness %q (expected 0-100)", arg)
		}
		return setBrightnessPercent(pct)
	case "save":
		if err := requireNoArg(action, arg); err != nil {
			return err
		}
		return saveBrightness()
	case "restore":
		if err := requireNoArg(action, arg); err != nil {
			return err
		}
		return restoreBrightness()
	}
	return fmt.Errorf("unknown brightness action %q", action)
}

// ----- POWER -----

func handlePowerCommand(action, arg string) error {
	if err := requireNoArg(action, arg); err != nil {
		return err
	}
	switch action {
	case "poweroff":
		return logindManagerCall("PowerOff")
	case "reboot":
		return logindManagerCall("Reboot")
	case "suspend":
		return logindManagerCall("Suspend")
	}
	return fmt.Errorf("unknown power action %q", action)
}
