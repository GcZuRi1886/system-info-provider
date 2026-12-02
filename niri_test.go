package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/GcZuRi1886/system-info-provider/types"
)

func strp(s string) *string { return &s }
func u64p(v uint64) *uint64 { return &v }

func TestBuildNiriState(t *testing.T) {
	tests := []struct {
		name       string
		workspaces []types.NiriWorkspace
		want       types.WorkspaceInfo
	}{
		{
			name: "single output excludes trailing empty workspace",
			workspaces: []types.NiriWorkspace{
				{ID: 1, Idx: 1, Output: strp("eDP-1"), IsActive: true, IsFocused: true, ActiveWindowID: u64p(10)},
				{ID: 2, Idx: 2, Output: strp("eDP-1"), ActiveWindowID: u64p(11)},
				{ID: 3, Idx: 3, Output: strp("eDP-1")},
			},
			want: types.WorkspaceInfo{Current: 1, List: []int{1, 2}, FocusedMonitor: "eDP-1"},
		},
		{
			name: "active empty workspace is included",
			workspaces: []types.NiriWorkspace{
				{ID: 1, Idx: 1, Output: strp("eDP-1"), ActiveWindowID: u64p(10)},
				{ID: 2, Idx: 2, Output: strp("eDP-1"), IsActive: true, IsFocused: true},
			},
			want: types.WorkspaceInfo{Current: 2, List: []int{1, 2}, FocusedMonitor: "eDP-1"},
		},
		{
			name: "multi output uses focused monitor only",
			workspaces: []types.NiriWorkspace{
				{ID: 1, Idx: 1, Output: strp("eDP-1"), IsActive: true, ActiveWindowID: u64p(10)},
				{ID: 2, Idx: 2, Output: strp("eDP-1"), ActiveWindowID: u64p(11)},
				{ID: 3, Idx: 3, Output: strp("eDP-1")},
				{ID: 4, Idx: 2, Output: strp("DP-1"), IsActive: true, IsFocused: true, ActiveWindowID: u64p(12)},
				{ID: 5, Idx: 1, Output: strp("DP-1"), ActiveWindowID: u64p(13)},
				{ID: 6, Idx: 3, Output: strp("DP-1")},
			},
			want: types.WorkspaceInfo{Current: 2, List: []int{1, 2}, FocusedMonitor: "DP-1"},
		},
		{
			name:       "nothing focused",
			workspaces: []types.NiriWorkspace{{ID: 1, Idx: 1, Output: strp("eDP-1")}},
			want:       types.WorkspaceInfo{List: []int{}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildNiriState(tt.workspaces)
			if !workspaceInfoEqual(got, &tt.want) {
				t.Errorf("got %+v, want %+v", *got, tt.want)
			}
		})
	}
}

func TestNiriWorkspaceTracker(t *testing.T) {
	tr := newNiriWorkspaceTracker()

	steps := []struct {
		line        string
		wantChanged bool
		want        types.WorkspaceInfo
	}{
		{
			line: `{"WorkspacesChanged":{"workspaces":[` +
				`{"id":1,"idx":1,"name":null,"output":"eDP-1","is_urgent":false,"is_active":true,"is_focused":true,"active_window_id":10},` +
				`{"id":2,"idx":2,"name":null,"output":"eDP-1","is_urgent":false,"is_active":false,"is_focused":false,"active_window_id":null},` +
				`{"id":3,"idx":1,"name":null,"output":"DP-1","is_urgent":false,"is_active":true,"is_focused":false,"active_window_id":20},` +
				`{"id":4,"idx":2,"name":null,"output":"DP-1","is_urgent":false,"is_active":false,"is_focused":false,"active_window_id":null}]}}`,
			wantChanged: true,
			want:        types.WorkspaceInfo{Current: 1, List: []int{1}, FocusedMonitor: "eDP-1"},
		},
		{
			// switch to the empty workspace on the same output
			line:        `{"WorkspaceActivated":{"id":2,"focused":true}}`,
			wantChanged: true,
			want:        types.WorkspaceInfo{Current: 2, List: []int{1, 2}, FocusedMonitor: "eDP-1"},
		},
		{
			// a window opens there
			line:        `{"WorkspaceActiveWindowChanged":{"workspace_id":2,"active_window_id":11}}`,
			wantChanged: true,
			want:        types.WorkspaceInfo{Current: 2, List: []int{1, 2}, FocusedMonitor: "eDP-1"},
		},
		{
			// focus moves to the other monitor
			line:        `{"WorkspaceActivated":{"id":3,"focused":true}}`,
			wantChanged: true,
			want:        types.WorkspaceInfo{Current: 1, List: []int{1}, FocusedMonitor: "DP-1"},
		},
		{
			// unrelated event
			line:        `{"WindowFocusChanged":{"id":20}}`,
			wantChanged: false,
			want:        types.WorkspaceInfo{Current: 1, List: []int{1}, FocusedMonitor: "DP-1"},
		},
	}

	for i, step := range steps {
		changed, err := tr.apply([]byte(step.line))
		if err != nil {
			t.Fatalf("step %d: apply error: %v", i, err)
		}
		if changed != step.wantChanged {
			t.Errorf("step %d: changed = %v, want %v", i, changed, step.wantChanged)
		}
		if got := tr.state(); !workspaceInfoEqual(got, &step.want) {
			t.Errorf("step %d: got %+v, want %+v", i, *got, step.want)
		}
	}

	// Activating a workspace on another output without focus must not steal focus
	// or deactivate workspaces on the focused output.
	if _, err := tr.apply([]byte(`{"WorkspaceActivated":{"id":1,"focused":false}}`)); err != nil {
		t.Fatal(err)
	}
	if !tr.workspaces[3].IsFocused || !tr.workspaces[3].IsActive || !tr.workspaces[1].IsActive || tr.workspaces[2].IsActive {
		t.Errorf("unexpected flags after unfocused activation: %+v", tr.workspaces)
	}
}

func TestParseNiriReplyErr(t *testing.T) {
	if _, err := parseNiriReply([]byte(`{"Err":"boom"}`)); err == nil {
		t.Fatal("expected error")
	}
}

// fakeNiri serves a minimal niri IPC socket for one-shot and event-stream requests.
func fakeNiri(t *testing.T, events []string) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "niri.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				line, err := r.ReadBytes('\n')
				if err != nil {
					return
				}
				var req string
				_ = json.Unmarshal(line, &req)
				switch req {
				case "Workspaces":
					conn.Write([]byte(`{"Ok":{"Workspaces":[{"id":1,"idx":1,"name":null,"output":"eDP-1","is_urgent":false,"is_active":true,"is_focused":true,"active_window_id":5}]}}` + "\n"))
				case "EventStream":
					conn.Write([]byte(`{"Ok":"Handled"}` + "\n"))
					for _, ev := range events {
						conn.Write([]byte(ev + "\n"))
					}
				default:
					conn.Write([]byte(`{"Err":"unknown request"}` + "\n"))
				}
			}(conn)
		}
	}()
	return sock
}

func TestNiriProviderOverSocket(t *testing.T) {
	sock := fakeNiri(t, []string{
		`{"WorkspacesChanged":{"workspaces":[{"id":1,"idx":1,"name":null,"output":"eDP-1","is_urgent":false,"is_active":true,"is_focused":true,"active_window_id":5},{"id":2,"idx":2,"name":null,"output":"eDP-1","is_urgent":false,"is_active":false,"is_focused":false,"active_window_id":null}]}}`,
		`{"WindowsChanged":{"windows":[]}}`,
		`{"WorkspaceActivated":{"id":2,"focused":true}}`,
		`{"WorkspaceActivated":{"id":2,"focused":true}}`,
	})
	old, had := os.LookupEnv("NIRI_SOCKET")
	os.Setenv("NIRI_SOCKET", sock)
	t.Cleanup(func() {
		if had {
			os.Setenv("NIRI_SOCKET", old)
		} else {
			os.Unsetenv("NIRI_SOCKET")
		}
	})

	p := NewNiriProvider()
	state, err := p.GetWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if want := (types.WorkspaceInfo{Current: 1, List: []int{1}, FocusedMonitor: "eDP-1"}); !workspaceInfoEqual(state, &want) {
		t.Errorf("GetWorkspaceState = %+v, want %+v", *state, want)
	}

	var mu sync.Mutex
	var got []types.WorkspaceInfo
	done := make(chan struct{})
	go func() {
		p.Listen(func(_ string, data any) {
			mu.Lock()
			got = append(got, *data.(types.Wrapper).Data.(*types.WorkspaceInfo))
			mu.Unlock()
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Listen did not return after stream closed")
	}

	want := []types.WorkspaceInfo{
		{Current: 1, List: []int{1}, FocusedMonitor: "eDP-1"},
		{Current: 2, List: []int{1, 2}, FocusedMonitor: "eDP-1"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d emits %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i].Current != want[i].Current || got[i].FocusedMonitor != want[i].FocusedMonitor || !slices.Equal(got[i].List, want[i].List) {
			t.Errorf("emit %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
