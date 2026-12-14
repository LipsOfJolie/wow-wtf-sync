//go:build windows

package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLocalRepositoryLockSerializesConcurrentCalls(t *testing.T) {
	localPath := filepath.Join(t.TempDir(), LocalRepoFolder)
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- withLocalRepositoryLock(localPath, func() error {
			close(firstEntered)
			<-releaseFirst
			return nil
		})
	}()
	<-firstEntered

	secondEntered := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- withLocalRepositoryLock(localPath, func() error {
			close(secondEntered)
			return nil
		})
	}()

	select {
	case <-secondEntered:
		t.Fatal("second operation entered while the first held the repository lock")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-secondEntered:
	case <-time.After(5 * time.Second):
		select {
		case err := <-secondDone:
			t.Fatalf("second operation failed before entering: %v", err)
		default:
			t.Fatal("second operation did not enter after the lock was released")
		}
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
}
