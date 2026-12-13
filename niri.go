package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"slices"

	"github.com/GcZuRi1886/system-info-provider/types"
)

// niriMaxLineSize bounds a single IPC line; full-state events such as
// WindowsChanged can be far larger than bufio.Scanner's 64 KB default.
const niriMaxLineSize = 16 * 1024 * 1024

// NiriProvider implements WorkspaceProvider for niri
type NiriProvider struct{}

// NewNiriProvider creates a new niri workspace provider
func NewNiriProvider() *NiriProvider {
	return &NiriProvider{}
}

// Name returns the compositor name
func (n *NiriProvider) Name() string {
	return "niri"
}

func (n *NiriProvider) dial() (net.Conn, error) {
	sock := os.Getenv("NIRI_SOCKET")
	if sock == "" {
		return nil, fmt.Errorf("NIRI_SOCKET is not set")
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, fmt.Errorf("cannot open niri socket: %v", err)
	}
	return conn, nil
}

func newNiriScanner(conn net.Conn) *bufio.Scanner {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), niriMaxLineSize)
	return scanner
}

// parseNiriReply decodes a niri reply line of the form {"Ok":...} or {"Err":"..."}
func parseNiriReply(line []byte) (json.RawMessage, error) {
	var reply struct {
		Ok  json.RawMessage `json:"Ok"`
		Err *string         `json:"Err"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return nil, fmt.Errorf("invalid niri reply: %v", err)
	}
	if reply.Err != nil {
		return nil, fmt.Errorf("niri error: %s", *reply.Err)
	}
	if reply.Ok == nil {
		return nil, fmt.Errorf("niri reply has neither Ok nor Err")
	}
	return reply.Ok, nil
}

// sendRequest writes a request on conn and reads its single reply line.
func (n *NiriProvider) sendRequest(conn net.Conn, scanner *bufio.Scanner, req string) (json.RawMessage, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(payload, '\n')); err != nil {
		return nil, fmt.Errorf("error writing niri request: %v", err)
	}
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("error reading niri reply: %v", err)
		}
		return nil, fmt.Errorf("niri closed the connection without replying")
	}
	return parseNiriReply(scanner.Bytes())
}

// GetWorkspaceState retrieves the current workspace state from niri
func (n *NiriProvider) GetWorkspaceState() (*types.WorkspaceInfo, error) {
	conn, err := n.dial()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	ok, err := n.sendRequest(conn, newNiriScanner(conn), "Workspaces")
	if err != nil {
		return nil, fmt.Errorf("error getting workspaces: %v", err)
	}

	var resp struct {
		Workspaces []types.NiriWorkspace `json:"Workspaces"`
	}
	if err := json.Unmarshal(ok, &resp); err != nil {
		return nil, fmt.Errorf("error parsing niri workspaces: %v", err)
	}
	return buildNiriState(resp.Workspaces), nil
}

// buildNiriState maps niri's per-output workspaces onto WorkspaceInfo:
// the focused workspace's output and idx, plus the idx of every workspace on
// that output that has windows or is active. Niri's trailing empty workspace
// is therefore left out.
func buildNiriState(workspaces []types.NiriWorkspace) *types.WorkspaceInfo {
	info := &types.WorkspaceInfo{List: []int{}}

	var focused *types.NiriWorkspace
	for i := range workspaces {
		if workspaces[i].IsFocused {
			focused = &workspaces[i]
			break
		}
	}
	if focused == nil {
		return info
	}

	info.Current = focused.Idx
	if focused.Output != nil {
		info.FocusedMonitor = *focused.Output
	}

	for _, ws := range workspaces {
		if !sameOutput(ws.Output, focused.Output) {
			continue
		}
		if ws.ActiveWindowID != nil || ws.IsActive {
			info.List = append(info.List, ws.Idx)
		}
	}
	slices.Sort(info.List)
	return info
}

func sameOutput(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// niriWorkspaceTracker keeps a local copy of niri's workspaces, updated from
// event-stream events.
type niriWorkspaceTracker struct {
	workspaces map[uint64]types.NiriWorkspace
}

func newNiriWorkspaceTracker() *niriWorkspaceTracker {
	return &niriWorkspaceTracker{workspaces: map[uint64]types.NiriWorkspace{}}
}

// apply processes one event line and reports whether workspace state may have changed.
func (t *niriWorkspaceTracker) apply(line []byte) (bool, error) {
	var event struct {
		WorkspacesChanged *struct {
			Workspaces []types.NiriWorkspace `json:"workspaces"`
		} `json:"WorkspacesChanged"`
		WorkspaceActivated *struct {
			ID      uint64 `json:"id"`
			Focused bool   `json:"focused"`
		} `json:"WorkspaceActivated"`
		WorkspaceActiveWindowChanged *struct {
			WorkspaceID    uint64  `json:"workspace_id"`
			ActiveWindowID *uint64 `json:"active_window_id"`
		} `json:"WorkspaceActiveWindowChanged"`
	}
	if err := json.Unmarshal(line, &event); err != nil {
		return false, err
	}

	switch {
	case event.WorkspacesChanged != nil:
		t.workspaces = make(map[uint64]types.NiriWorkspace, len(event.WorkspacesChanged.Workspaces))
		for _, ws := range event.WorkspacesChanged.Workspaces {
			t.workspaces[ws.ID] = ws
		}
		return true, nil

	case event.WorkspaceActivated != nil:
		ev := event.WorkspaceActivated
		target, ok := t.workspaces[ev.ID]
		if !ok {
			return false, nil
		}
		for id, ws := range t.workspaces {
			if sameOutput(ws.Output, target.Output) {
				ws.IsActive = id == ev.ID
			}
			if ev.Focused {
				ws.IsFocused = id == ev.ID
			}
			t.workspaces[id] = ws
		}
		return true, nil

	case event.WorkspaceActiveWindowChanged != nil:
		ev := event.WorkspaceActiveWindowChanged
		ws, ok := t.workspaces[ev.WorkspaceID]
		if !ok {
			return false, nil
		}
		ws.ActiveWindowID = ev.ActiveWindowID
		t.workspaces[ev.WorkspaceID] = ws
		return true, nil
	}
	return false, nil
}

func (t *niriWorkspaceTracker) state() *types.WorkspaceInfo {
	list := make([]types.NiriWorkspace, 0, len(t.workspaces))
	for _, ws := range t.workspaces {
		list = append(list, ws)
	}
	return buildNiriState(list)
}

func workspaceInfoEqual(a, b *types.WorkspaceInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Current == b.Current &&
		a.FocusedMonitor == b.FocusedMonitor &&
		slices.Equal(a.List, b.List)
}

// Listen starts listening for workspace events from niri
func (n *NiriProvider) Listen(emit func(dataType string, data any)) {
	conn, err := n.dial()
	if err != nil {
		log.Printf("Error opening niri event stream: %v", err)
		return
	}
	defer conn.Close()

	scanner := newNiriScanner(conn)
	if _, err := n.sendRequest(conn, scanner, "EventStream"); err != nil {
		log.Printf("Error starting niri event stream: %v", err)
		return
	}

	// Niri sends the full current state right after the stream starts, so the
	// first WorkspacesChanged event provides the initial emit.
	tracker := newNiriWorkspaceTracker()
	var last *types.WorkspaceInfo
	for scanner.Scan() {
		changed, err := tracker.apply(scanner.Bytes())
		if err != nil {
			log.Printf("Error parsing niri event: %v", err)
			continue
		}
		if !changed {
			continue
		}
		state := tracker.state()
		if workspaceInfoEqual(state, last) {
			continue
		}
		last = state
		emit("workspace", types.Wrapper{Type: "workspace", Data: state})
	}

	if err := scanner.Err(); err != nil {
		log.Printf("Error reading niri event stream: %v", err)
	}
}

// SwitchWorkspace focuses workspace index n on the focused monitor
func (n *NiriProvider) SwitchWorkspace(idx int) error {
	conn, err := n.dial()
	if err != nil {
		return err
	}
	defer conn.Close()

	req := map[string]any{
		"Action": map[string]any{
			"FocusWorkspace": map[string]any{
				"reference": map[string]any{"Index": idx},
			},
		},
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(payload, '\n')); err != nil {
		return fmt.Errorf("error writing niri request: %v", err)
	}
	scanner := newNiriScanner(conn)
	if !scanner.Scan() {
		return fmt.Errorf("niri closed the connection without replying")
	}
	_, err = parseNiriReply(scanner.Bytes())
	return err
}
