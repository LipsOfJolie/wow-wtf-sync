package main

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSyncTimestampRoundTripsSevenFractionalDigits(t *testing.T) {
	root := t.TempDir()
	want := time.Date(2026, 12, 14, 4, 1, 1, 513257200, time.UTC)

	if err := writeSyncTimestamp(root, want); err != nil {
		t.Fatal(err)
	}
	data, _, err := readSyncTimestamp(root)
	if err != nil {
		t.Fatal(err)
	}
	if !data.Equal(want) {
		t.Fatalf("read timestamp = %s, want %s", data, want)
	}
	if got := formatSyncTimestamp(data); got != "2026-12-14T04:01:01.5132572Z" {
		t.Fatalf("formatted timestamp = %q", got)
	}
}

func TestSyncTimestampMissingAndInvalidValues(t *testing.T) {
	root := t.TempDir()
	if _, found, err := readSyncTimestamp(root); err != nil || found {
		t.Fatalf("missing timestamp = found %t, err %v; want not found without error", found, err)
	}
	if err := writeFileAtomically(filepath.Join(root, syncTimestampFileName), []byte("not-a-time"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readSyncTimestamp(root); err == nil {
		t.Fatal("invalid timestamp was accepted")
	}
}

func TestGitUploadProgressReportsUploadedBytes(t *testing.T) {
	var reports []GitUploadProgress
	reader := &gitUploadProgressReadCloser{
		ReadCloser: io.NopCloser(strings.NewReader("payload")),
		total:      7,
		report:     func(progress GitUploadProgress) { reports = append(reports, progress) },
		lastReport: time.Now(),
	}
	buffer := make([]byte, 16)
	if _, err := reader.Read(buffer); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Read(buffer); err != io.EOF {
		t.Fatalf("final read error = %v, want EOF", err)
	}
	if len(reports) == 0 {
		t.Fatal("upload progress callback was not called")
	}
	last := reports[len(reports)-1]
	if last.Uploaded != 7 || last.Total != 7 {
		t.Fatalf("reported upload = %d/%d, want 7/7", last.Uploaded, last.Total)
	}
}
