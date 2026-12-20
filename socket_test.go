package main

import (
	"bufio"
	"bytes"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GcZuRi1886/system-info-provider/types"
	"github.com/godbus/dbus/v5"
)

func startTestServer(t *testing.T) (string, net.Listener) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.sock")
	l, err := connectToSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return path, l
}

func dialTestServer(t *testing.T, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	r := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatalf("no welcome: %v", err)
	}
	return c, r
}

func request(t *testing.T, c net.Conn, r *bufio.Reader, line string) string {
	t.Helper()
	fmt.Fprintf(c, "%s\n", line)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	reply, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("%q: %v", line, err)
	}
	return strings.TrimSpace(reply)
}

func subscriberCount(infoType string) int {
	subscribers.RLock()
	defer subscribers.RUnlock()
	return len(subscribers.m[infoType])
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSlowClientDoesNotBlockBroadcast(t *testing.T) {
	path, _ := startTestServer(t)
	stuck, stuckR := dialTestServer(t, path)
	request(t, stuck, stuckR, "SUB SYSTEM") // then never reads again
	live, liveR := dialTestServer(t, path)
	request(t, live, liveR, "SUB SYSTEM")

	// The live client keeps reading
	var received sync.WaitGroup
	received.Add(1)
	go func() {
		defer received.Done()
		live.SetReadDeadline(time.Now().Add(10 * time.Second))
		for {
			line, err := liveR.ReadString('\n')
			if err != nil || strings.Contains(line, "last") {
				return
			}
		}
	}()

	payload := map[string]string{"x": strings.Repeat("A", 8192)}
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ { // ~8 MB, far beyond the socket buffer
			broadcast("SYSTEM", payload)
		}
		broadcast("SYSTEM", map[string]string{"x": "last"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("broadcast blocked on a client that does not read")
	}
	received.Wait()
	waitFor(t, "stuck client to be dropped", func() bool { return subscriberCount("SYSTEM") == 1 })
}

func TestOverlongLineDisconnects(t *testing.T) {
	path, _ := startTestServer(t)
	c, r := dialTestServer(t, path)
	go c.Write(bytes.Repeat([]byte("A"), maxClientLineSize+1))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	reply, _ := r.ReadString('\n')
	if strings.TrimSpace(reply) != "ERROR line too long" {
		t.Errorf("got %q, want the line-too-long error", reply)
	}
	if _, err := r.ReadString('\n'); err == nil {
		t.Error("connection still open after an over-long line")
	}
}

func TestSubscriptionTypes(t *testing.T) {
	path, _ := startTestServer(t)
	c, r := dialTestServer(t, path)

	for _, line := range []string{"SUB junk", "SUB "} {
		if got := request(t, c, r, line); got != "ERROR unknown subscription type" {
			t.Errorf("%q -> %q", line, got)
		}
	}
	subscribers.RLock()
	_, junk := subscribers.m["JUNK"]
	subscribers.RUnlock()
	if junk {
		t.Error("unknown type was added to the subscriber map")
	}

	// The legacy alias must receive live workspace updates, not only the snapshot
	if got := request(t, c, r, "SUB hyprland"); got != "OK subscribed to HYPRLAND" {
		t.Fatalf("SUB hyprland -> %q", got)
	}
	broadcast("workspace", types.Wrapper{Type: "workspace", Data: &types.WorkspaceInfo{Current: 3}})
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("no workspace update for the HYPRLAND alias: %v", err)
		}
		if strings.Contains(line, `"current_workspace":3`) {
			break
		}
	}

	c.Close()
	waitFor(t, "empty subscriber sets to be removed", func() bool {
		subscribers.RLock()
		defer subscribers.RUnlock()
		_, ok := subscribers.m["WORKSPACE"]
		return !ok
	})
}

func TestSubBluetoothBeforeListenerDoesNotPanic(t *testing.T) {
	path, _ := startTestServer(t)
	c, r := dialTestServer(t, path)
	if got := request(t, c, r, "SUB BLUETOOTH"); got != "OK subscribed to BLUETOOTH" {
		t.Fatalf("SUB BLUETOOTH -> %q", got)
	}
	// Still alive and answering
	if got := request(t, c, r, "CMD"); !strings.HasPrefix(got, "ERROR usage") {
		t.Fatalf("CMD -> %q", got)
	}
}

func TestAcceptLoopStopsWhenListenerCloses(t *testing.T) {
	var buf safeBuffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	_, l := startTestServer(t)
	l.Close()
	time.Sleep(200 * time.Millisecond)
	if n := strings.Count(buf.String(), "Accept error"); n > 0 {
		t.Errorf("accept loop kept running after close: %d errors logged", n)
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestBrightnessRejectsNonFinite(t *testing.T) {
	// Rejected before anything reaches logind
	for _, arg := range []string{"NaN", "nan", "Inf", "-Inf", "101", "-1", "abc"} {
		if err := handleBrightnessCommand("set", arg); err == nil || !strings.Contains(err.Error(), "invalid brightness") {
			t.Errorf("set %q: got %v, want invalid brightness", arg, err)
		}
	}
}

func TestSeekRejectsNonFinite(t *testing.T) {
	players := map[string]*mprisPlayer{
		"p": {busName: mprisPrefix + "test", canSeek: true, status: "Playing",
			metadata: map[string]dbus.Variant{}},
	}
	// Rejected before the (nil) D-Bus connection is used
	for _, arg := range []string{"NaN", "Inf", "1e300", "-1", "x"} {
		err := handleMediaCommand(nil, players, mediaCommand{action: "seek", arg: arg})
		if err == nil || !strings.Contains(err.Error(), "invalid seek position") {
			t.Errorf("seek %q: got %v, want invalid seek position", arg, err)
		}
	}
}

func TestCopyBluetoothInfoIsDeep(t *testing.T) {
	info := &types.BluetoothInfo{Devices: map[string]*types.BluetoothDevice{"a": {Name: "old"}}}
	cp := copyBluetoothInfo(info)
	info.Devices["a"].Name = "new"
	info.Devices["b"] = &types.BluetoothDevice{}
	if cp.Devices["a"].Name != "old" || len(cp.Devices) != 1 {
		t.Error("copy shares state with the original")
	}
}
