//go:build !windows

package main

import "context"

func withLocalRepositoryLock(_ string, operation func() error) error {
	return operation()
}

func withLocalRepositoryLockContext(ctx context.Context, _ string, operation func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return operation()
}
