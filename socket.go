package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/GcZuRi1886/system-info-provider/types"
	"golang.org/x/sys/unix"
)

const (
	// Longest request line a client may send
	maxClientLineSize = 64 * 1024
	// Messages queued for a client that is not reading; past this it is dropped
	clientQueueSize = 256
	// A single write that takes longer than this drops the client
	clientWriteTimeout = 10 * time.Second
)

// Types a client can subscribe to, mapped to the stream they receive
var subscriptionTypes = map[string]string{
	"SYSTEM":     "SYSTEM",
	"WORKSPACE":  "WORKSPACE",
	"HYPRLAND":   "WORKSPACE", // legacy alias
	"BLUETOOTH":  "BLUETOOTH",
	"BRIGHTNESS": "BRIGHTNESS",
	"MEDIA":      "MEDIA",
	"WIFI":       "WIFI",
	"WIRED":      "WIRED",
	"VPN":        "VPN",
}

// client is one socket connection. Messages go through a queue drained by its
// own writer goroutine, so a client that stops reading never blocks the
// streams: once its queue is full it is disconnected.
type client struct {
	conn      net.Conn
	out       chan string
	done      chan struct{}
	closeOnce sync.Once
}

func newClient(conn net.Conn) *client {
	c := &client{conn: conn, out: make(chan string, clientQueueSize), done: make(chan struct{})}
	go c.writeLoop()
	return c
}

func (c *client) writeLoop() {
	for {
		select {
		case <-c.done:
			return
		case msg := <-c.out:
			c.conn.SetWriteDeadline(time.Now().Add(clientWriteTimeout))
			if _, err := c.conn.Write([]byte(msg)); err != nil {
				log.Printf("Write error: %v", err)
				c.close()
				return
			}
		}
	}
}

// send queues msg without blocking; a client whose queue is full is dropped
func (c *client) send(msg string) {
	select {
	case <-c.done:
		return
	default:
	}
	select {
	case c.out <- msg:
	default:
		log.Println("Client not reading, disconnecting it")
		c.close()
	}
}

func (c *client) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		removeClientFromAllTypes(c)
		c.conn.Close()
	})
}

// Groups of clients subscribed to each info type
var subscribers = struct {
	sync.RWMutex
	m map[string]map[*client]bool // type → set of clients
}{m: make(map[string]map[*client]bool)}

// Broadcast message of a specific type to all subscribers of that type
func broadcast(infoType string, data any) {
	msg, err := marshalData(data)
	if err != nil {
		log.Printf("Error marshaling data for broadcast: %v", err)
		return
	}

	subscribers.RLock()
	clients := make([]*client, 0, len(subscribers.m[strings.ToUpper(infoType)]))
	for c := range subscribers.m[strings.ToUpper(infoType)] {
		clients = append(clients, c)
	}
	subscribers.RUnlock()

	for _, c := range clients {
		c.send(msg)
	}
}

func marshalData(data any) (string, error) {
	msgBytes, err := json.Marshal(data)
	if err != nil {
		return "", fmt.Errorf("JSON marshal error: %w", err)
	}
	return string(msgBytes) + "\n", nil
}

// Subscribe a client to a data type
func subscribe(c *client, infoType string) {
	subscribers.Lock()
	defer subscribers.Unlock()

	if subscribers.m[infoType] == nil {
		subscribers.m[infoType] = make(map[*client]bool)
	}

	log.Println("Subscribing client to", infoType)

	subscribers.m[infoType][c] = true
}

// Remove client from all subscription lists
func removeClientFromAllTypes(c *client) {
	subscribers.Lock()
	defer subscribers.Unlock()

	for infoType, clients := range subscribers.m {
		delete(clients, c)
		if len(clients) == 0 {
			delete(subscribers.m, infoType)
		}
	}
}

// Handle an individual client session
func handleClient(conn net.Conn) {
	c := newClient(conn)
	defer c.close()
	c.send("Welcome to the system info socket server!\n")

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 4096), maxClientLineSize)

	for scanner.Scan() {
		// Only drop the line ending: command arguments (SSIDs, connection
		// names) may legitimately start or end with spaces
		cmd := strings.TrimLeft(strings.TrimRight(scanner.Text(), "\r\n"), " \t")

		if strings.TrimSpace(cmd) == "" {
			continue
		}

		// Example: "SUB CPU" or "SUB MEMORY"
		parts := strings.SplitN(cmd, " ", 2)

		if len(parts) == 2 && strings.ToUpper(parts[0]) == "SUB" {
			requested := strings.ToUpper(strings.TrimSpace(parts[1]))
			infoType, ok := subscriptionTypes[requested]
			if !ok {
				c.send("ERROR unknown subscription type\n")
				continue
			}
			subscribe(c, infoType)
			c.send("OK subscribed to " + requested + "\n")
			getInitialStates(c, infoType)
			continue
		}

		// Example: "CMD MEDIA play-pause" or "CMD MEDIA seek 42.5"
		if strings.ToUpper(parts[0]) == "CMD" {
			c.send(handleCommand(cmd) + "\n")
			continue
		}

		c.send("ERROR unknown command\n")
	}

	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		log.Println("Client sent an over-long line, disconnecting it")
		c.conn.SetWriteDeadline(time.Now().Add(time.Second))
		c.conn.Write([]byte("ERROR line too long\n"))
	}
	log.Println("Client disconnected")
}

func getInitialStates(c *client, infoType string) {

	switch infoType {
	case "WORKSPACE":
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
					c.send(msg)
				}
			}
		}
	case "MEDIA":
		msg, err := marshalData(getCachedMediaState())
		if err == nil {
			c.send(msg)
		}
	case "BLUETOOTH", "WIFI", "WIRED", "VPN":
		// Filled by the listeners; nothing to send before their first state
		if wrapper, ok := getCachedState(strings.ToLower(infoType)); ok {
			msg, err := marshalData(wrapper)
			if err == nil {
				c.send(msg)
			}
		}
	case "BRIGHTNESS":
		wrapper, err := getBrightnessState()
		if err == nil {
			msg, err := marshalData(wrapper)
			if err == nil {
				c.send(msg)
			}
		}
	}
}

// removeStaleSocket deletes a socket file left behind by an instance that is
// gone. A live instance's socket is left alone, as is anything not a socket.
func removeStaleSocket(socketPath string) error {
	info, err := os.Lstat(socketPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket", socketPath)
	}
	if conn, err := net.DialTimeout("unix", socketPath, time.Second); err == nil {
		conn.Close()
		return fmt.Errorf("another instance is already listening on %s", socketPath)
	}
	return os.Remove(socketPath)
}

// peerUID returns the user id of the process on the other end of conn
func peerUID(conn net.Conn) (uint32, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}

var ownUID = uint32(os.Getuid())

// connectToSocket creates and listens on the Unix socket
func connectToSocket(socketPath string) (net.Listener, error) {
	if err := removeStaleSocket(socketPath); err != nil {
		return nil, fmt.Errorf("cannot use socket path: %w", err)
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on unix socket: %w", err)
	}
	// Clients can power off the machine and change the network: only the
	// owner may connect, independent of the umask
	if err := os.Chmod(socketPath, 0o600); err != nil {
		listener.Close()
		return nil, fmt.Errorf("failed to restrict socket permissions: %w", err)
	}

	log.Printf("Server listening on %s", socketPath)

	// Accept clients
	go func() {
		var backoff time.Duration
		for {
			conn, err := listener.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				// E.g. out of file descriptors: retrying at once would spin
				// and flood the log
				backoff = min(max(2*backoff, 50*time.Millisecond), time.Second)
				log.Printf("Accept error: %v (retrying in %v)", err, backoff)
				time.Sleep(backoff)
				continue
			}
			backoff = 0

			// Second line of defence behind the file mode (root can connect
			// regardless of it, and is allowed to)
			if uid, err := peerUID(conn); err != nil || (uid != ownUID && uid != 0) {
				log.Printf("Rejecting client (uid %d): %v", uid, err)
				conn.Close()
				continue
			}

			log.Println("Client connected")
			go handleClient(conn)
		}
	}()

	return listener, nil
}
