package main

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	logindService   = "org.freedesktop.login1"
	logindPath      = dbus.ObjectPath("/org/freedesktop/login1")
	logindManager   = "org.freedesktop.login1.Manager"
	logindSession   = "org.freedesktop.login1.Session"
	logindCallLimit = 5 * time.Second
)

// logindCall calls a logind method on the system bus. A shared connection is
// fine here since nothing subscribes to signals on it.
func logindCall(path dbus.ObjectPath, method string, args ...any) error {
	conn, err := dbus.SystemBus()
	if err != nil {
		return fmt.Errorf("system bus: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), logindCallLimit)
	defer cancel()
	return conn.Object(logindService, path).CallWithContext(ctx, method, 0, args...).Err
}

// logindManagerCall runs PowerOff, Reboot or Suspend (non-interactive, so
// polkit decides without prompting, like `systemctl poweroff` from a script)
func logindManagerCall(method string) error {
	return logindCall(logindPath, logindManager+"."+method, false)
}

// ----- Brightness -----

// Raw value stored by "CMD BRIGHTNESS save", put back by "restore"
var savedBrightness struct {
	sync.Mutex
	value int
	valid bool
}

// setBrightnessRaw writes the backlight through logind, which lets the
// session's user change it without root or udev rules
func setBrightnessRaw(value int) error {
	backlightPath, err := findBacklightPath()
	if err != nil {
		return err
	}
	// "auto" resolves to the caller's session, or the user's display session
	// for processes outside one (such as this systemd user service)
	return logindCall(logindPath+"/session/auto", logindSession+".SetBrightness",
		"backlight", filepath.Base(backlightPath), uint32(value))
}

func setBrightnessPercent(pct float64) error {
	backlightPath, err := findBacklightPath()
	if err != nil {
		return err
	}
	maximum, err := readBrightnessInt(filepath.Join(backlightPath, "max_brightness"))
	if err != nil {
		return err
	}
	return setBrightnessRaw(int(math.Round(pct / 100 * float64(maximum))))
}

func saveBrightness() error {
	backlightPath, err := findBacklightPath()
	if err != nil {
		return err
	}
	current, err := readBrightnessInt(filepath.Join(backlightPath, "brightness"))
	if err != nil {
		return err
	}
	savedBrightness.Lock()
	defer savedBrightness.Unlock()
	savedBrightness.value, savedBrightness.valid = current, true
	return nil
}

func restoreBrightness() error {
	savedBrightness.Lock()
	value, valid := savedBrightness.value, savedBrightness.valid
	savedBrightness.valid = false
	savedBrightness.Unlock()
	if !valid {
		return fmt.Errorf("no saved brightness")
	}
	return setBrightnessRaw(value)
}
