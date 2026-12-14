package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const syncTimestampFileName = ".wow-wtf-sync-timestamp.txt"
const syncTimestampLayout = "2006-01-02T15:04:05.0000000Z"

func formatSyncTimestamp(timestamp time.Time) string {
	return timestamp.UTC().Format(syncTimestampLayout)
}

func readSyncTimestamp(root string) (time.Time, bool, error) {
	path, err := securePathUnder(root, syncTimestampFileName)
	if err != nil {
		return time.Time{}, false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	timestamp, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse sync timestamp in %q: %w", path, err)
	}
	return timestamp, true, nil
}

func writeSyncTimestamp(root string, timestamp time.Time) error {
	path, err := securePathUnder(root, syncTimestampFileName)
	if err != nil {
		return err
	}
	data := []byte(formatSyncTimestamp(timestamp) + "\n")
	if err := writeFileAtomically(path, data, 0o600); err != nil {
		return fmt.Errorf("write sync timestamp %q: %w", path, err)
	}
	return nil
}

func syncTimestampInCommit(commit *object.Commit) (time.Time, bool, error) {
	tree, err := commit.Tree()
	if err != nil {
		return time.Time{}, false, err
	}
	files := tree.Files()
	defer files.Close()
	var timestampFile *object.File
	for {
		file, nextErr := files.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return time.Time{}, false, nextErr
		}
		if file.Name == syncTimestampFileName {
			timestampFile = file
			break
		}
	}
	if timestampFile == nil {
		return time.Time{}, false, nil
	}
	if !timestampFile.Mode.IsRegular() {
		return time.Time{}, false, fmt.Errorf("sync timestamp in commit %s is not a regular file", commit.Hash)
	}
	reader, err := timestampFile.Reader()
	if err != nil {
		return time.Time{}, false, err
	}
	content, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return time.Time{}, false, err
	}
	timestamp, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(content)))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse sync timestamp in commit %s: %w", commit.Hash, err)
	}
	return timestamp, true, nil
}

func readRepositoryHeadSyncTimestamp(repoPath string) (time.Time, bool, error) {
	repo, err := git.PlainOpen(repoPath)
	if err != nil {
		return time.Time{}, false, err
	}
	head, err := repo.Head()
	if err != nil {
		return time.Time{}, false, err
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return time.Time{}, false, err
	}
	return syncTimestampInCommit(commit)
}
