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

func (l *windowsGUILock) Close() error {
	l.mu.Lock()
	h := l.handle
	l.handle = 0
	l.mu.Unlock()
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
	return &windowsGUILock{handle: handle}, nil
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
