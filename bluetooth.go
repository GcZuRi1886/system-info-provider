package main

import (
	"fmt"
	"log"

	"github.com/GcZuRi1886/system-info-provider/types"
	"github.com/godbus/dbus/v5"
)

func listenForBluetoothChanges(emit func(dataType string, data any)) {
	// Own connection: signals on a shared one would reach other listeners too
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		log.Printf("Bluetooth: failed to connect to system bus: %v", err)
		return
	}
	defer conn.Close()

	// Subscribe before loading the state so no change in between is missed
	rule := "type='signal',sender='org.bluez',interface='org.freedesktop.DBus.Properties',member='PropertiesChanged'"
	if call := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, rule); call.Err != nil {
		log.Printf("Bluetooth: failed to add D-Bus match: %v", call.Err)
		return
	}
	c := make(chan *dbus.Signal, 10)
	conn.Signal(c)

	info := &types.BluetoothInfo{Devices: make(map[string]*types.BluetoothDevice)}
	if err := loadInitialBluezState(conn, info); err != nil {
		log.Printf("Bluetooth: %v", err)
		return
	}
	emitIfChanged(emit, "bluetooth", copyBluetoothInfo(info))

	for signalMsg := range c {
		handleSignal(signalMsg, info)
		emitIfChanged(emit, "bluetooth", copyBluetoothInfo(info))
	}
	log.Println("Bluetooth: signal channel closed")
}

// copyBluetoothInfo returns a deep copy: the emitted state is cached and read
// by other goroutines while the listener keeps updating its own copy
func copyBluetoothInfo(info *types.BluetoothInfo) *types.BluetoothInfo {
	out := &types.BluetoothInfo{Powered: info.Powered, Devices: make(map[string]*types.BluetoothDevice, len(info.Devices))}
	for path, dev := range info.Devices {
		d := *dev
		out.Devices[path] = &d
	}
	return out
}

// Load initial device + adapter state
func loadInitialBluezState(conn *dbus.Conn, info *types.BluetoothInfo) error {
	obj := conn.Object("org.bluez", dbus.ObjectPath("/"))
	var managed map[dbus.ObjectPath]map[string]map[string]dbus.Variant

	err := obj.Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&managed)
	if err != nil {
		return fmt.Errorf("failed to get managed objects: %w", err)
	}

	for path, ifaces := range managed {
		if adapter, ok := ifaces["org.bluez.Adapter1"]; ok {
			info.Powered = getVariantBool(adapter["Powered"])
		}

		if dev, ok := ifaces["org.bluez.Device1"]; ok {
			devPath := string(path)
			d := &types.BluetoothDevice{
				Name:      getVariantString(dev["Name"]),
				Address:   getVariantString(dev["Address"]),
				Connected: getVariantBool(dev["Connected"]),
				Paired:    getVariantBool(dev["Paired"]),
				Trusted:   getVariantBool(dev["Trusted"]),
				Adapter:   parseAdapterFromPath(devPath),
			}
			info.Devices[devPath] = d
		}
	}
	return nil
}

// Handle BlueZ property change events
func handleSignal(signalMsg *dbus.Signal, info *types.BluetoothInfo) {
	if len(signalMsg.Body) < 3 {
		return
	}
	iface, ok := signalMsg.Body[0].(string)
	if !ok {
		return
	}

	changedProps, _ := signalMsg.Body[1].(map[string]dbus.Variant)
	path := string(signalMsg.Path)

	switch iface {
	case "org.bluez.Device1":
		dev, ok := info.Devices[path]
		if !ok {
			dev = &types.BluetoothDevice{Adapter: parseAdapterFromPath(path)}
			info.Devices[path] = dev
		}
		for k, v := range changedProps {
			switch k {
			case "Name":
				dev.Name = getVariantString(v)
			case "Address":
				dev.Address = getVariantString(v)
			case "Connected":
				dev.Connected = getVariantBool(v)
			case "Paired":
				dev.Paired = getVariantBool(v)
			case "Trusted":
				dev.Trusted = getVariantBool(v)
			}
		}
	case "org.bluez.Adapter1":
		if powered, ok := changedProps["Powered"]; ok {
			info.Powered = getVariantBool(powered)
		}
	}
}

func getVariantString(v dbus.Variant) string {
	if val, ok := v.Value().(string); ok {
		return val
	}
	return ""
}

func getVariantBool(v dbus.Variant) bool {
	if val, ok := v.Value().(bool); ok {
		return val
	}
	return false
}

func parseAdapterFromPath(path string) string {
	// e.g. /org/bluez/hci0/dev_XX_XX_XX_XX_XX_XX
	if len(path) < 10 {
		return ""
	}
	for i := 10; i < len(path); i++ {
		if path[i] == '/' {
			return path[10:i]
		}
	}
	return ""
}
