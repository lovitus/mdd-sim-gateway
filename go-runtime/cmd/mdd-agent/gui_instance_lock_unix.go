//go:build gui && !windows

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

type unixGUILock struct {
	mu   sync.Mutex
	file *os.File
}

func (l *unixGUILock) Close() error {
	l.mu.Lock()
	f := l.file
	l.file = nil
	l.mu.Unlock()
	if f == nil {
		return nil
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}

func acquireGUIInstanceLock(scopeKey string) (io.Closer, error) {
	return acquireGUIInstanceLockInDir("", scopeKey)
}

func acquireGUIInstanceLockInDir(baseDir, scopeKey string) (io.Closer, error) {
	if baseDir == "" {
		dir, err := os.UserCacheDir()
		if err != nil || dir == "" {
			dir = os.TempDir()
		}
		baseDir = filepath.Join(dir, "MDD")
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare GUI lock directory: %w", err)
	}
	lockPath := filepath.Join(baseDir, "gui-"+guiInstanceScopeHash(scopeKey)+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open GUI instance lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errGUIAlreadyRunning
		}
		return nil, fmt.Errorf("lock GUI instance: %w", err)
	}
	return &unixGUILock{file: f}, nil
}

func showGUIAlreadyRunningNotice(message string) {
	_, _ = fmt.Fprintln(os.Stderr, message)
}
