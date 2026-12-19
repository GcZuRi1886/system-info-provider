package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/GcZuRi1886/system-info-provider/types"
)

// Groups of clients subscribed to each info type
var subscribers = struct {
	sync.RWMutex
	m map[string]map[net.Conn]bool // type → set of connections
}{m: make(map[string]map[net.Conn]bool)}

// Broadcast message of a specific type to all subscribers of that type
func broadcast(infoType string, data any) {
	msg, err := marshalData(data)
	if err != nil {
		log.Printf("Error marshaling data for broadcast: %v", err)
		return
	}

	// Copy the connections so the lock is released before writing:
	// writeToConn takes the write lock when it removes a broken client
	subscribers.RLock()
	conns := make([]net.Conn, 0, len(subscribers.m[strings.ToUpper(infoType)]))
	for c := range subscribers.m[strings.ToUpper(infoType)] {
		conns = append(conns, c)
	}
	subscribers.RUnlock()

	for _, c := range conns {
		writeToConn(c, msg)
	}
}

func marshalData(data any) (string, error) {
	msgBytes, err := json.Marshal(data)
	if err != nil {
		return "", fmt.Errorf("JSON marshal error: %w", err)
	}
	return string(msgBytes) + "\n", nil
}

func writeToConn(c net.Conn, msg string) {
	_, err := c.Write([]byte(msg))
	if err != nil {
		log.Printf("Write error: %v", err)
		removeClientFromAllTypes(c)
		c.Close()
	}
}

// Subscribe a client to a data type
func subscribe(c net.Conn, infoType string) {
	subscribers.Lock()
	defer subscribers.Unlock()

	if subscribers.m[infoType] == nil {
		subscribers.m[infoType] = make(map[net.Conn]bool)
	}
	
	log.Println("Subscribing client to", infoType)

	subscribers.m[infoType][c] = true
}

// Remove client from all subscription lists
func removeClientFromAllTypes(c net.Conn) {
	subscribers.Lock()
	defer subscribers.Unlock()

	for _, conns := range subscribers.m {
		delete(conns, c)
	}
}

// Handle an individual client session
func handleClient(conn net.Conn) {
	defer conn.Close()
	conn.Write([]byte("Welcome to the system info socket server!\n"))

	reader := bufio.NewReader(conn)

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			log.Println("Client disconnected")
			removeClientFromAllTypes(conn)
			return
		}

		// Only drop the line ending: command arguments (SSIDs, connection
		// names) may legitimately start or end with spaces
		cmd := strings.TrimLeft(strings.TrimRight(line, "\r\n"), " \t")

		if strings.TrimSpace(cmd) == "" {
			continue
		}

		// Example: "SUB CPU" or "SUB MEMORY"
		parts := strings.SplitN(cmd, " ", 2)

		if len(parts) == 2 && strings.ToUpper(parts[0]) == "SUB" {
			infoType := strings.ToUpper(strings.TrimSpace(parts[1]))
			subscribe(conn, infoType)
			conn.Write([]byte("OK subscribed to " + infoType + "\n"))
			getInitialStates(conn, infoType)
			continue
		}

		// Example: "CMD MEDIA play-pause" or "CMD MEDIA seek 42.5"
		if strings.ToUpper(parts[0]) == "CMD" {
			conn.Write([]byte(handleCommand(cmd) + "\n"))
			continue
		}

		conn.Write([]byte("ERROR unknown command\n"))
	}
}

func getInitialStates(conn net.Conn, infoType string) {

	switch infoType {
	case "BLUETOOTH":
		// Initial emit of current bluetooth state
		var bluetoothDataWrapper = initBluetoothDataWrapper()
		loadInitialBluezState(bluetoothDataWrapper.Data.(*types.BluetoothInfo))
		msg, err := marshalData(bluetoothDataWrapper)
		if err == nil {
			writeToConn(conn, msg)
		}
	case "WORKSPACE", "HYPRLAND":
		// Initial emit of current workspace state (compositor-agnostic)
		provider := getWorkspaceProvider()
		if provider != nil {
			state, err := provider.GetWorkspaceState()
			if err == nil {
				state.Compositor = provider.Name()
				wrapper := types.Wrapper{
					Type: "workspace",
					Data: state,
				}
				msg, err := marshalData(wrapper)
				if err == nil {
					writeToConn(conn, msg)
				}
			}
		}
	case "MEDIA":
		msg, err := marshalData(getCachedMediaState())
		if err == nil {
			writeToConn(conn, msg)
		}
	case "WIFI", "WIRED", "VPN":
		// Filled by the NetworkManager listener; nothing to send before its first state
		if wrapper, ok := getCachedState(strings.ToLower(infoType)); ok {
			msg, err := marshalData(wrapper)
			if err == nil {
				writeToConn(conn, msg)
			}
		}
	case "BRIGHTNESS":
		wrapper, err := getBrightnessState()
		if err == nil {
			msg, err := marshalData(wrapper)
			if err == nil {
				writeToConn(conn, msg)
			}
		}
	}
}

// connectToSocket creates and listens on the Unix socket
func connectToSocket(socketPath string) (net.Listener, error) {

	// Remove stale socket file
	if _, err := os.Stat(socketPath); err == nil {
		if err := os.Remove(socketPath); err != nil {
			return nil, fmt.Errorf("failed removing stale socket: %w", err)
		}
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on unix socket: %w", err)
	}

	log.Printf("Server listening on %s", socketPath)

	// Accept clients
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				log.Printf("Accept error: %v", err)
				continue
			}

			log.Println("Client connected")
			go handleClient(conn)
		}
	}()

	return listener, nil
}
