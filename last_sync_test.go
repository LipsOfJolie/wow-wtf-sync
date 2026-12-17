package main

import (
	"testing"
	"time"
)

func TestFormatStatusSummaryShowsCheckAndSync(t *testing.T) {
	text := textForLanguage("ru")
	when := time.Date(2026, time.October, 31, 10, 12, 0, 0, time.Local)
	got := formatStatusSummary(when.Format(time.RFC3339), text.statusSynced, when.Format(time.RFC3339), text.lastPushSuccess, text)
	want := "Последняя проверка: 31.10.2026 10:12\nПоследняя синхронизация: Успешный Push 31.10.2026 10:12"
	if got != want {
		t.Errorf("formatStatusSummary() = %q, want %q", got, want)
	}
}

func TestFormatLastSyncDistinguishesSuccessfulSync(t *testing.T) {
	text := textForLanguage("ru")
	when := time.Date(2026, time.October, 31, 10, 12, 0, 0, time.Local)
	got := formatLastSync(when.Format(time.RFC3339), text.lastPushSuccess, text)
	want := "Последняя синхронизация: Успешный Push 31.10.2026 10:12"
	if got != want {
		t.Errorf("formatLastSync() = %q, want %q", got, want)
	}
}

func TestFormatLastSyncShowsNeverWhenNoSyncWasRecorded(t *testing.T) {
	text := textForLanguage("ru")
	if got := formatLastSync("", "", text); got != text.lastSyncNever {
		t.Errorf("formatLastSync() = %q, want %q", got, text.lastActivityNever)
	}
}

func TestFormatStatusWithHistoryCombinesCurrentAndPreviousStatus(t *testing.T) {
	text := textForLanguage("ru")
	when := time.Date(2026, time.October, 31, 10, 12, 0, 0, time.Local)
	got := formatStatusWithHistory(text.syncFailed, when.Format(time.RFC3339), text.statusSynced, when.Format(time.RFC3339), text.lastPullSuccess, text)
	want := "❌ Ошибка синхронизации: \nПоследняя проверка: 31.10.2026 10:12\nПоследняя синхронизация: Успешный Pull 31.10.2026 10:12"
	if got != want {
		t.Errorf("formatStatusWithHistory() = %q, want %q", got, want)
	}
}
