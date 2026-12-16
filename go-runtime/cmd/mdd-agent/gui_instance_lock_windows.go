//go:build gui && windows

package main

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsGUILock struct {
	mu     sync.Mutex
	handle windows.Handle
}

var activeWindowsGUILock struct {
	mu    sync.Mutex
	scope string
	lock  *windowsGUILock
}

func (l *windowsGUILock) Close() error {
	l.mu.Lock()
	h := l.handle
	l.handle = 0
	l.mu.Unlock()

	activeWindowsGUILock.mu.Lock()
	if activeWindowsGUILock.lock == l {
		activeWindowsGUILock.lock = nil
		activeWindowsGUILock.scope = ""
	}
	activeWindowsGUILock.mu.Unlock()

	if h == 0 {
		return nil
	}
	return windows.CloseHandle(h)
}

func acquireGUIInstanceLock(scopeKey string) (io.Closer, error) {
	nameStr := `Local\MDDAgentGUI-` + guiInstanceScopeHash(scopeKey)
	namePtr, err := windows.UTF16PtrFromString(nameStr)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateMutex(nil, false, namePtr)
	if err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			if handle != 0 {
				_ = windows.CloseHandle(handle)
			}
			return nil, errGUIAlreadyRunning
		}
		return nil, fmt.Errorf("create GUI instance mutex: %w", err)
	}
	lock := &windowsGUILock{handle: handle}
	activeWindowsGUILock.mu.Lock()
	activeWindowsGUILock.scope = scopeKey
	activeWindowsGUILock.lock = lock
	activeWindowsGUILock.mu.Unlock()
	return lock, nil
}

// releaseActiveWindowsGUILock temporarily releases the single-instance mutex so
// an elevated child relaunched via UAC ("runas") can acquire it immediately.
// If relaunch fails or is cancelled by the user, calling restore re-acquires it.
func releaseActiveWindowsGUILock() (restore func()) {
	activeWindowsGUILock.mu.Lock()
	lock := activeWindowsGUILock.lock
	scope := activeWindowsGUILock.scope
	activeWindowsGUILock.lock = nil
	activeWindowsGUILock.scope = ""
	activeWindowsGUILock.mu.Unlock()

	if lock == nil {
		return func() {}
	}
	_ = lock.Close()
	return func() {
		if reacquired, err := acquireGUIInstanceLock(scope); err == nil {
			if winLock, ok := reacquired.(*windowsGUILock); ok {
				lock.mu.Lock()
				winLock.mu.Lock()
				lock.handle = winLock.handle
				winLock.handle = 0
				winLock.mu.Unlock()
				lock.mu.Unlock()
				activeWindowsGUILock.mu.Lock()
				activeWindowsGUILock.scope = scope
				activeWindowsGUILock.lock = lock
				activeWindowsGUILock.mu.Unlock()
			}
		}
	}
}

func showGUIAlreadyRunningNotice(message string) {
	text, err := syscall.UTF16PtrFromString(message)
	if err != nil {
		return
	}
	title, err := syscall.UTF16PtrFromString("MDD Agent")
	if err != nil {
		return
	}
	user32 := syscall.NewLazyDLL("user32.dll")
	messageBox := user32.NewProc("MessageBoxW")
	const mbOKInfoTopmost = 0x00000000 | 0x00000040 | 0x00040000
	_, _, _ = messageBox.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), mbOKInfoTopmost)
}
