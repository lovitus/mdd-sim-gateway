//go:build gui && (darwin || windows)

package main

import (
	"errors"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
)

func TestGUISummaryUsesTypedServiceAndRuntimeState(t *testing.T) {
	value := map[string]any{
		"service": map[string]any{"state": "running"},
		"runtime": agentcontrol.Snapshot{State: agentcontrol.StateRunning},
		"topology": agentlink.TopologySnapshot{
			ReaderCondition: agentlink.ReaderReady, Readers: []agentlink.ReaderFact{}, ModemCondition: agentlink.ModemDisabled,
		},
	}
	if got := guiSummary(value); got != "服务：running    运行时：running    PC/SC：ready    Modem：disabled" {
		t.Fatalf("summary=%q", got)
	}
}

func TestGUISummaryDoesNotInventRuntimeHealth(t *testing.T) {
	value := map[string]any{"runtime_error": "connection refused"}
	if got := guiSummary(value); got != "运行时：unavailable    PC/SC：unavailable    Modem：unavailable" {
		t.Fatalf("summary=%q", got)
	}
}

func TestGUIBuildDefaultsToGUICommand(t *testing.T) {
	if got := defaultLaunchCommand(); got != "gui" {
		t.Fatalf("default launch command=%q", got)
	}
}

func TestGUIInstanceLockPreventsDuplicateAndReleasesOnClose(t *testing.T) {
	scope := filepath.Join(t.TempDir(), "agent.json")
	if runtime.GOOS != "windows" {
		// Ensure unix flock lock directory is isolated per test.
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		t.Setenv("HOME", t.TempDir())
	}
	first, err := acquireGUIInstanceLock(scope)
	if err != nil {
		t.Fatalf("first acquireGUIInstanceLock failed: %v", err)
	}
	second, err := acquireGUIInstanceLock(scope)
	if !errors.Is(err, errGUIAlreadyRunning) {
		if second != nil {
			_ = second.Close()
		}
		_ = first.Close()
		t.Fatalf("second acquireGUIInstanceLock err=%v, want %v", err, errGUIAlreadyRunning)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first lock Close failed: %v", err)
	}
	third, err := acquireGUIInstanceLock(scope)
	if err != nil {
		t.Fatalf("third acquireGUIInstanceLock after close failed: %v", err)
	}
	_ = third.Close()
}
