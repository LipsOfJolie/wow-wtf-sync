//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"
)

func withLocalRepositoryLock(localPath string, operation func() error) error {
	return withLocalRepositoryLockContext(context.Background(), localPath, operation)
}

func withLocalRepositoryLockContext(ctx context.Context, localPath string, operation func() error) error {
	absolutePath, err := filepath.Abs(localPath)
	if err != nil {
		return fmt.Errorf("resolve local repository path for locking: %w", err)
	}
	lockName := fmt.Sprintf("Local\\WoWWTFSync-%x", sha256.Sum256([]byte(strings.ToLower(filepath.Clean(absolutePath)))))
	lockNamePtr, err := windows.UTF16PtrFromString(lockName)
	if err != nil {
		return fmt.Errorf("create local repository lock name: %w", err)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	mutex, err := windows.CreateMutex(nil, false, lockNamePtr)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return fmt.Errorf("create local repository lock: %w", err)
	}
	defer windows.CloseHandle(mutex)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		result, err := windows.WaitForSingleObject(mutex, 250)
		if err != nil {
			return fmt.Errorf("wait for local repository lock: %w", err)
		}
		if result == uint32(windows.WAIT_TIMEOUT) {
			continue
		}
		if result != windows.WAIT_OBJECT_0 && result != windows.WAIT_ABANDONED {
			return fmt.Errorf("wait for local repository lock returned unexpected result %#x", result)
		}
		break
	}

	operationErr := operation()
	if err := windows.ReleaseMutex(mutex); err != nil {
		return fmt.Errorf("release local repository lock: %w", err)
	}
	return operationErr
}
