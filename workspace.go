package main

import (
	"sync"

	"github.com/GcZuRi1886/system-info-provider/types"
)

// WorkspaceProvider is an interface for compositor-specific workspace implementations
type WorkspaceProvider interface {
	// GetWorkspaceState retrieves the current workspace state
	GetWorkspaceState() (*types.WorkspaceInfo, error)
	// Listen starts listening for workspace events and calls emit on changes
	Listen(emit func(dataType string, data any))
	// Name returns the compositor name
	Name() string
	// SwitchWorkspace focuses workspace n (as reported in workspace_list)
	SwitchWorkspace(n int) error
}

var (
	workspaceProviderOnce sync.Once
	workspaceProvider     WorkspaceProvider
)

// getWorkspaceProvider returns the provider of the detected compositor,
// detected once and shared by the listener, snapshots and commands.
// It is nil when no supported compositor runs.
func getWorkspaceProvider() WorkspaceProvider {
	workspaceProviderOnce.Do(func() {
		workspaceProvider = NewWorkspaceProvider()
	})
	return workspaceProvider
}

// NewWorkspaceProvider creates a workspace provider for the detected compositor
func NewWorkspaceProvider() WorkspaceProvider {
	compositor := DetectCompositor()
	switch compositor {
	case CompositorHyprland:
		return NewHyprlandProvider()
	case CompositorMango:
		return NewMangoProvider()
	case CompositorNiri:
		return NewNiriProvider()
	default:
		return nil
	}
}
