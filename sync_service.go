package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

type syncService struct {
	text                     uiText
	setStatus                func(string)
	setProgress              func(float64, bool)
	setProgressIndeterminate func(bool)
	isGameRunning            func() (bool, error)
}

func prepareRepository(ctx context.Context, config Config) (string, error) {
	localRepoPath, err := getLocalRepoPath()
	if err != nil {
		return "", err
	}
	if _, err := GetRepositoryContext(ctx, localRepoPath, config.RepoURL, config.GitHubToken); err != nil {
		return "", err
	}
	return getLocalRepoPath()
}

func getLocalRepoPath() (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("не удалось определить папку данных пользователя: %w", err)
	}

	localRepoPath := filepath.Join(cacheDir, "WoWWTFSync", LocalRepoFolder)
	if err := rejectUnsafePathComponents(filepath.Dir(localRepoPath)); err != nil {
		return "", fmt.Errorf("unsafe application cache directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(localRepoPath), 0700); err != nil {
		return "", fmt.Errorf("не удалось создать папку данных приложения %q: %w", filepath.Dir(localRepoPath), err)
	}
	activePath, err := resolveLocalRepositoryPath(localRepoPath)
	if err != nil {
		return "", fmt.Errorf("не удалось определить рабочую копию репозитория: %w", err)
	}
	return activePath, nil
}

func (service syncService) push(ctx context.Context, config Config, force bool) error {
	if config.GamePath == "" || config.RepoURL == "" || config.GitHubToken == "" {
		return errors.New(service.text.fieldsRequired)
	}
	maxFileSize := int64(MaxPushFileSizeMB) * 1024 * 1024
	exclusions := syncExclusions{Paths: config.ExcludedFiles, IgnoreBak: config.IgnoreBak}
	manifest, err := scanSavedVariables(config.GamePath, maxFileSize, exclusions)
	if err != nil {
		return fmt.Errorf("%s%w", service.text.gameReadError, err)
	}
	for _, file := range manifest.oversized {
		log.Printf("WARNING: skipping file larger than %d MB: %q (%d bytes)", MaxPushFileSizeMB, file.Path, file.Size)
	}
	sizeMB := manifest.totalSize / (1024 * 1024)
	if sizeMB > MaxFolderSizeMB {
		return fmt.Errorf(service.text.folderTooLarge, sizeMB, MaxFolderSizeMB)
	}

	localRepoPath, err := prepareRepository(ctx, config)
	if err != nil {
		return fmt.Errorf("%s%w", service.text.repositoryError, err)
	}
	selectedPaths := make([]string, len(manifest.files))
	for index, file := range manifest.files {
		selectedPaths[index] = file.path
	}
	if err := copySavedVariablesManifest(config.GamePath, localRepoPath, maxFileSize, manifest); err != nil {
		return fmt.Errorf("%s%w", service.text.gameReadError, err)
	}
	if err := removeTrackedFilesMissingFromSourceWithExclusions(config.GamePath, localRepoPath, maxFileSize, exclusions); err != nil {
		return fmt.Errorf("%s%w", service.text.gameReadError, err)
	}

	syncTimestamp := time.Now().UTC()
	if err := writeSyncTimestamp(localRepoPath, syncTimestamp); err != nil {
		return fmt.Errorf("%s%w", service.text.repositoryError, err)
	}
	selectedPaths = append(selectedPaths, syncTimestampFileName)
	ctx = withGitUploadProgress(ctx, func(progress GitUploadProgress) {
		status := fmt.Sprintf(
			service.text.uploadProgress,
			formatDataSize(progress.Uploaded),
			formatDataSize(progress.Total),
			formatDataSize(progress.BytesPerSecond),
		)
		if progress.Total <= 0 {
			status = fmt.Sprintf(service.text.uploadProgressUnknown, formatDataSize(progress.Uploaded), formatDataSize(progress.BytesPerSecond))
			service.setProgressIndeterminate(true)
		} else {
			service.setProgress(float64(progress.Uploaded)/float64(progress.Total), true)
		}
		service.setStatus(status)
	})
	if err := GitPushContextWithExclusions(ctx, localRepoPath, config.GitHubToken, "Synchronize selected folder from WoWWTFSync", selectedPaths, force, exclusions); err != nil {
		return fmt.Errorf("%s%w", service.text.pushError, err)
	}
	if err := writeSyncTimestamp(config.GamePath, syncTimestamp); err != nil {
		return fmt.Errorf("%s%w", service.text.gameReadError, err)
	}
	return nil
}

func (service syncService) pull(ctx context.Context, config Config, force bool) error {
	if config.GamePath == "" || config.RepoURL == "" || config.GitHubToken == "" {
		return errors.New(service.text.fieldsRequired)
	}
	ctx = withGitDownloadProgress(ctx, func(progress GitDownloadProgress) {
		status := fmt.Sprintf(
			service.text.downloadProgress,
			formatDataSize(progress.Downloaded),
			formatDataSize(progress.Total),
			formatDataSize(progress.BytesPerSecond),
		)
		if progress.Total <= 0 {
			status = fmt.Sprintf(
				service.text.downloadProgressUnknown,
				formatDataSize(progress.Downloaded),
				formatDataSize(progress.BytesPerSecond),
			)
			service.setProgressIndeterminate(true)
		} else {
			service.setProgress(float64(progress.Downloaded)/float64(progress.Total), true)
		}
		service.setStatus(status)
	})
	if err := requireGameStopped(service.isGameRunning); err != nil {
		return fmt.Errorf("%s%w", service.text.pullWhileGameOpen, err)
	}
	service.setStatus(service.text.repositoryConnecting)
	service.setProgressIndeterminate(true)
	localRepoPath, err := prepareRepository(ctx, config)
	if err != nil {
		return fmt.Errorf("%s%w", service.text.repositoryError, err)
	}
	if !force {
		// Check before creating a backup; GitPullContext rechecks before resetting the worktree.
		if err := ensureCleanWorktree(localRepoPath); err != nil {
			return fmt.Errorf("%s%w", service.text.localChangesPullBlocked, err)
		}
	}
	if err := requireGameStopped(service.isGameRunning); err != nil {
		return fmt.Errorf("%s%w", service.text.pullWhileGameOpen, err)
	}
	service.setStatus(service.text.backupCreating)
	if _, err := CreateBackup(config.GamePath); err != nil {
		return fmt.Errorf("%s%w", service.text.backupWarning, err)
	}

	exclusions := syncExclusions{Paths: config.ExcludedFiles, IgnoreBak: config.IgnoreBak}
	maxFileSize := int64(MaxPushFileSizeMB) * 1024 * 1024
	previousPaths, err := trackedRepositoryFilesWithExclusions(localRepoPath, maxFileSize, exclusions)
	if err != nil {
		return fmt.Errorf("%s%w", service.text.repositoryError, err)
	}
	service.setStatus(service.text.pullDownloading)
	service.setProgress(0, true)
	if err := GitPullContext(ctx, localRepoPath, config.GitHubToken, force); err != nil {
		return fmt.Errorf("%s%w", service.text.pullError, err)
	}
	service.setStatus(service.text.gameUpdating)
	service.setProgressIndeterminate(true)
	if err := copyTrackedSavedVariablesWithExclusions(localRepoPath, config.GamePath, maxFileSize, exclusions); err != nil {
		return fmt.Errorf("%s%w", service.text.gameCopyError, err)
	}
	if err := removeTrackedFilesDeletedFromRepositoryWithExclusions(config.GamePath, localRepoPath, previousPaths, maxFileSize, exclusions); err != nil {
		return fmt.Errorf("%s%w", service.text.gameCopyError, err)
	}
	timestamp, found, err := readRepositoryHeadSyncTimestamp(localRepoPath)
	if err != nil {
		return fmt.Errorf("%s%w", service.text.repositoryError, err)
	}
	if !found {
		timestamp = time.Now().UTC()
	}
	if err := writeSyncTimestamp(localRepoPath, timestamp); err != nil {
		return fmt.Errorf("%s%w", service.text.repositoryError, err)
	}
	if err := writeSyncTimestamp(config.GamePath, timestamp); err != nil {
		return fmt.Errorf("%s%w", service.text.gameCopyError, err)
	}
	return nil
}
