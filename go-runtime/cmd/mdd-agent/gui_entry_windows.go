//go:build gui && windows

package main

import (
	"log"
	"strings"
	"syscall"
	"unsafe"
)

func notifyExistingGUIInstance(opts guiLaunchOptions) bool {
	if opts.Minimized {
		// Resident instance already running in background; nothing to wake.
		return true
	}
	className, err := syscall.UTF16PtrFromString(trayMessageWindowClass)
	if err != nil {
		return false
	}
	user32 := syscall.NewLazyDLL("user32.dll")
	findWindowW := user32.NewProc("FindWindowW")
	postMessageW := user32.NewProc("PostMessageW")
	hwnd, _, _ := findWindowW.Call(uintptr(unsafe.Pointer(className)), 0)
	if hwnd == 0 {
		return false
	}
	_, _, _ = postMessageW.Call(hwnd, wmMDDShowUI, 0, 0)
	return true
}

func runPlatformGUI(settings config, configPath string, opts guiLaunchOptions) error {
	switch strings.ToLower(strings.TrimSpace(opts.UI)) {
	case "fyne":
		return runFyneGUI(settings, configPath)
	case "", "webview2":
		fallbackFyne, err := runWindowsWebView2Host(settings, configPath, opts)
		if err != nil {
			log.Printf("mdd-agent webview2 host ended with error: %v", err)
			return err
		}
		if fallbackFyne {
			return runFyneGUI(settings, configPath)
		}
		return nil
	default:
		log.Printf("mdd-agent unknown -ui=%q, defaulting to webview2", opts.UI)
		fallbackFyne, err := runWindowsWebView2Host(settings, configPath, opts)
		if err != nil {
			return err
		}
		if fallbackFyne {
			return runFyneGUI(settings, configPath)
		}
		return nil
	}
}
