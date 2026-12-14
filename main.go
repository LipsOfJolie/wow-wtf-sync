package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/widget"
	"fyne.io/systray"
)

type Config struct {
	GamePath       string   `json:"game_path"`
	RepoURL        string   `json:"repo_url"`
	GitHubToken    string   `json:"github_token"`
	StartMinimized bool     `json:"start_minimized"`
	AutoSync       bool     `json:"auto_sync"`
	Autostart      bool     `json:"autostart"`
	LastSyncTime   string   `json:"last_sync_time,omitempty"`
	LastSyncStatus string   `json:"last_sync_status,omitempty"`
	ExcludedFiles  []string `json:"excluded_files,omitempty"`
	IgnoreBak      bool     `json:"ignore_bak,omitempty"`
}

const ConfigFileName = "config.json"
const LocalRepoFolder = "local_repo"
const MaxFolderSizeMB = 150
const MaxPushFileSizeMB = 80
const LargeFileThresholdMB = 5

func formatDataSize(bytes int64) string {
	units := [...]string{"B", "KiB", "MiB", "GiB", "TiB"}
	size := float64(bytes)
	unit := 0
	for size >= 1024 && unit < len(units)-1 {
		size /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%.0f %s", size, units[unit])
	}
	return fmt.Sprintf("%.1f %s", size, units[unit])
}

//go:embed icon.png
var windowIconPNG []byte

func main() {
	text := textForLanguage(systemLanguage())
	myApp := app.NewWithID("wow.sync.launcher")
	windowIcon := fyne.NewStaticResource("icon.png", windowIconPNG)
	myApp.SetIcon(windowIcon)
	myWindow := myApp.NewWindow("WoWWTFSync")
	myWindow.SetIcon(windowIcon)
	myWindow.Resize(fyne.NewSize(600, 620))

	config, err := loadConfig()
	configLoadError := err
	if err != nil {
		if config == nil {
			config = &Config{}
		}
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(os.Stderr, "load config:", err)
		}
	}

	var configMu sync.Mutex
	var operationMu sync.Mutex
	var manualOperationPending atomic.Bool
	var backgroundCancelMu sync.Mutex
	var cancelBackgroundOperation context.CancelFunc
	cancelBackground := func() {
		backgroundCancelMu.Lock()
		if cancelBackgroundOperation != nil {
			cancelBackgroundOperation()
		}
		backgroundCancelMu.Unlock()
	}
	setBackgroundCancel := func(cancel context.CancelFunc) {
		backgroundCancelMu.Lock()
		cancelBackgroundOperation = cancel
		backgroundCancelMu.Unlock()
	}
	clearBackgroundCancel := func() {
		backgroundCancelMu.Lock()
		cancelBackgroundOperation = nil
		backgroundCancelMu.Unlock()
	}
	getConfig := func() Config {
		configMu.Lock()
		defer configMu.Unlock()
		return *config
	}
	gamePathEntry := widget.NewEntry()
	gamePathEntry.SetPlaceHolder(text.gamePathPlaceholder)
	gamePathEntry.SetText(config.GamePath)

	repoUrlEntry := widget.NewEntry()
	repoUrlEntry.SetPlaceHolder(text.repoURLPlaceholder)
	repoUrlEntry.SetText(config.RepoURL)

	tokenEntry := widget.NewPasswordEntry()
	tokenEntry.SetPlaceHolder(text.tokenPlaceholder)
	tokenEntry.SetText(config.GitHubToken)

	connectionLabel := widget.NewLabel(text.connectionChecking)
	statusLabel := widget.NewLabel(formatStatusWithHistory(
		text.setupInstructions,
		config.LastSyncTime,
		config.LastSyncStatus,
		text,
	))
	statusLabel.Wrapping = fyne.TextWrapBreak
	copyStatusButton := widget.NewButton(text.copyStatusButton, func() {
		myWindow.Clipboard().SetContent(statusLabel.Text)
	})
	progressBar := widget.NewProgressBar()
	progressBar.Hide()
	progressBarInfinite := widget.NewProgressBarInfinite()
	progressBarInfinite.Hide()

	setStatus := func(status string) {
		fyne.Do(func() {
			cfg := getConfig()
			statusLabel.SetText(formatStatusWithHistory(status, cfg.LastSyncTime, cfg.LastSyncStatus, text))
		})
	}
	setProgress := func(value float64, visible bool) {
		fyne.Do(func() {
			if visible {
				progressBarInfinite.Hide()
				progressBar.Show()
				progressBar.SetValue(value)
			} else {
				progressBar.Hide()
				progressBarInfinite.Hide()
			}
		})
	}
	setProgressIndeterminate := func(visible bool) {
		fyne.Do(func() {
			if visible {
				progressBar.Hide()
				progressBarInfinite.Show()
			} else {
				progressBarInfinite.Hide()
			}
		})
	}
	recordStatus := func(status string) {
		now := time.Now()
		configMu.Lock()
		config.LastSyncTime = now.Format(time.RFC3339)
		config.LastSyncStatus = status
		saveErr := saveConfig(config)
		savedConfig := *config
		configMu.Unlock()

		fyne.Do(func() {
			statusLabel.SetText(formatStatusWithHistory(status, savedConfig.LastSyncTime, savedConfig.LastSyncStatus, text))
			if saveErr != nil {
				statusLabel.SetText(formatStatusWithHistory(text.saveError+saveErr.Error(), savedConfig.LastSyncTime, savedConfig.LastSyncStatus, text))
			}
		})
	}

	var pullBtn *widget.Button
	var pushBtn *widget.Button
	var trayStatusItem *fyne.MenuItem
	var trayAutoSyncItem *fyne.MenuItem
	var trayMenu *fyne.Menu
	var autoSyncCheck *widget.Check
	var autoSyncUpdating bool
	var setAutoSyncEnabled func(bool)
	var requestManualSyncChoice func()
	githubReady := make(chan struct{})
	refreshTrayStatus := func() {
		fyne.Do(func() {
			cfg := getConfig()
			trayStatusItem.Label = formatLastSync(cfg.LastSyncTime, cfg.LastSyncStatus, text)
			trayMenu.Refresh()
		})
	}

	persistSyncResult := func(action string, err error) {
		var resultText, notification string
		if err != nil {
			resultText = text.syncFailed + err.Error()
			notification = text.syncFailed + err.Error()
			setStatus(resultText)
		} else {
			switch action {
			case "push":
				resultText = text.lastPushSuccess
				notification = text.lastPushSuccess
			case "pull":
				resultText = text.lastPullSuccess
				notification = text.lastPullSuccess
			default:
				resultText = text.statusSynced
				notification = text.statusSynced
			}
			setStatus(resultText)
		}
		if err == nil {
			recordStatus(resultText)
			refreshTrayStatus()
		}
		myApp.SendNotification(fyne.NewNotification("WoWWTFSync", notification))
	}

	// All repository operations use the same lock because the worktree is shared.
	runPush := func(ctx context.Context, cfg Config, force bool) error {
		if cfg.GamePath == "" || cfg.RepoURL == "" || cfg.GitHubToken == "" {
			return errors.New(text.fieldsRequired)
		}
		maxFileSize := int64(MaxPushFileSizeMB) * 1024 * 1024
		exclusions := syncExclusions{Paths: cfg.ExcludedFiles, IgnoreBak: cfg.IgnoreBak}
		sizeBytes, oversizedFiles, err := savedVariablesFileSizesWithExclusions(cfg.GamePath, maxFileSize, exclusions)
		if err != nil {
			return fmt.Errorf("%s%w", text.gameReadError, err)
		}
		for _, file := range oversizedFiles {
			log.Printf("WARNING: skipping file larger than %d MB: %q (%d bytes)", MaxPushFileSizeMB, file.Path, file.Size)
		}
		sizeMB := sizeBytes / (1024 * 1024)
		if sizeMB > MaxFolderSizeMB {
			return fmt.Errorf(text.folderTooLarge, sizeMB, MaxFolderSizeMB)
		}
		localRepoPath, err := getLocalRepoPath()
		if err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		if _, err := GetRepositoryContext(ctx, localRepoPath, cfg.RepoURL, cfg.GitHubToken); err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		localRepoPath, err = getLocalRepoPath()
		if err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		selectedPaths, err := listSavedVariablesFilesWithExclusions(cfg.GamePath, exclusions)
		if err != nil {
			return fmt.Errorf("%s%w", text.gameReadError, err)
		}
		if err := copySavedVariablesFilesWithExclusions(cfg.GamePath, localRepoPath, maxFileSize, exclusions); err != nil {
			return fmt.Errorf("%s%w", text.gameReadError, err)
		}
		if err := removeTrackedFilesMissingFromSourceWithExclusions(cfg.GamePath, localRepoPath, maxFileSize, exclusions); err != nil {
			return fmt.Errorf("%s%w", text.gameReadError, err)
		}
		syncTimestamp := time.Now().UTC()
		if err := writeSyncTimestamp(localRepoPath, syncTimestamp); err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		selectedPaths = append(selectedPaths, syncTimestampFileName)
		ctx = withGitUploadProgress(ctx, func(progress GitUploadProgress) {
			status := fmt.Sprintf(
				text.uploadProgress,
				formatDataSize(progress.Uploaded),
				formatDataSize(progress.Total),
				formatDataSize(progress.BytesPerSecond),
			)
			if progress.Total <= 0 {
				status = fmt.Sprintf(text.uploadProgressUnknown, formatDataSize(progress.Uploaded), formatDataSize(progress.BytesPerSecond))
				setProgressIndeterminate(true)
			} else {
				setProgress(float64(progress.Uploaded)/float64(progress.Total), true)
			}
			setStatus(status)
		})
		if err := GitPushContextWithExclusions(ctx, localRepoPath, cfg.GitHubToken, "Synchronize selected folder from WoWWTFSync", selectedPaths, force, exclusions); err != nil {
			return fmt.Errorf("%s%w", text.pushError, err)
		}
		if err := writeSyncTimestamp(cfg.GamePath, syncTimestamp); err != nil {
			return fmt.Errorf("%s%w", text.gameReadError, err)
		}
		return nil
	}

	runPull := func(ctx context.Context, cfg Config, force bool) error {
		if cfg.GamePath == "" || cfg.RepoURL == "" || cfg.GitHubToken == "" {
			return errors.New(text.fieldsRequired)
		}
		ctx = withGitDownloadProgress(ctx, func(progress GitDownloadProgress) {
			status := fmt.Sprintf(
				text.downloadProgress,
				formatDataSize(progress.Downloaded),
				formatDataSize(progress.Total),
				formatDataSize(progress.BytesPerSecond),
			)
			if progress.Total <= 0 {
				status = fmt.Sprintf(
					text.downloadProgressUnknown,
					formatDataSize(progress.Downloaded),
					formatDataSize(progress.BytesPerSecond),
				)
				setProgressIndeterminate(true)
			} else {
				setProgress(float64(progress.Downloaded)/float64(progress.Total), true)
			}
			setStatus(status)
		})
		if err := requireGameStopped(isGameRunning); err != nil {
			return fmt.Errorf("%s%w", text.pullWhileGameOpen, err)
		}
		setStatus(text.repositoryConnecting)
		setProgressIndeterminate(true)
		localRepoPath, err := getLocalRepoPath()
		if err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		if _, err := GetRepositoryContext(ctx, localRepoPath, cfg.RepoURL, cfg.GitHubToken); err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		localRepoPath, err = getLocalRepoPath()
		if err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		if !force {
			if err := ensureCleanWorktree(localRepoPath); err != nil {
				return fmt.Errorf("%s%w", text.localChangesPullBlocked, err)
			}
		}
		if err := requireGameStopped(isGameRunning); err != nil {
			return fmt.Errorf("%s%w", text.pullWhileGameOpen, err)
		}
		setStatus(text.backupCreating)
		if _, err := CreateBackup(cfg.GamePath); err != nil {
			return fmt.Errorf("%s%w", text.backupWarning, err)
		}
		exclusions := syncExclusions{Paths: cfg.ExcludedFiles, IgnoreBak: cfg.IgnoreBak}
		previousPaths, err := trackedRepositoryFilesWithExclusions(localRepoPath, int64(MaxPushFileSizeMB)*1024*1024, exclusions)
		if err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		setStatus(text.pullDownloading)
		setProgress(0, true)
		if err := GitPullContext(ctx, localRepoPath, cfg.GitHubToken, force); err != nil {
			return fmt.Errorf("%s%w", text.pullError, err)
		}
		setStatus(text.gameUpdating)
		setProgressIndeterminate(true)
		if err := copyTrackedSavedVariablesWithExclusions(localRepoPath, cfg.GamePath, int64(MaxPushFileSizeMB)*1024*1024, exclusions); err != nil {
			return fmt.Errorf("%s%w", text.gameCopyError, err)
		}
		if err := removeTrackedFilesDeletedFromRepositoryWithExclusions(cfg.GamePath, localRepoPath, previousPaths, int64(MaxPushFileSizeMB)*1024*1024, exclusions); err != nil {
			return fmt.Errorf("%s%w", text.gameCopyError, err)
		}
		timestamp, found, err := readRepositoryHeadSyncTimestamp(localRepoPath)
		if err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		if !found {
			timestamp = time.Now().UTC()
		}
		if err := writeSyncTimestamp(localRepoPath, timestamp); err != nil {
			return fmt.Errorf("%s%w", text.repositoryError, err)
		}
		if err := writeSyncTimestamp(cfg.GamePath, timestamp); err != nil {
			return fmt.Errorf("%s%w", text.gameCopyError, err)
		}
		return nil
	}

	var runAutomaticSync func()
	runAutomaticSync = func() {
		if manualOperationPending.Load() {
			return
		}
		cfg := getConfig()
		if cfg.GamePath == "" || cfg.RepoURL == "" || cfg.GitHubToken == "" {
			setStatus(text.fieldsRequired)
			return
		}

		operationMu.Lock()
		defer operationMu.Unlock()
		if manualOperationPending.Load() {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		setBackgroundCancel(cancel)
		defer func() {
			cancel()
			clearBackgroundCancel()
		}()
		setProgress(0.2, true)
		defer setProgress(0, false)

		localRepoPath, err := getLocalRepoPath()
		if err != nil {
			persistSyncResult("auto", fmt.Errorf("%s%w", text.repositoryError, err))
			return
		}
		_, err = getRepositoryStatusWithRetriesContext(
			ctx,
			localRepoPath,
			cfg.RepoURL,
			cfg.GitHubToken,
			gitStartupAttempts,
			gitStartupRetryInterval,
		)
		if err != nil {
			if errors.Is(err, context.Canceled) && manualOperationPending.Load() {
				return
			}
			var repositoryErr *repositoryStatusError
			if errors.As(err, &repositoryErr) && repositoryErr.stage == "repository" {
				if isRepositoryTimeout(err) {
					setStatus(text.retryingConnection)
					time.AfterFunc(repositoryRetryInterval, func() {
						if getConfig().AutoSync {
							go runAutomaticSync()
						}
					})
					return
				}
				persistSyncResult("auto", fmt.Errorf("%s%w", text.repositoryError, err))
				return
			}
			if isRepositoryTimeout(err) {
				setStatus(text.retryingConnection)
				time.AfterFunc(repositoryRetryInterval, func() {
					if getConfig().AutoSync {
						go runAutomaticSync()
					}
				})
				return
			}
			persistSyncResult("auto", fmt.Errorf("%s%w", text.compareError, err))
			return
		}
		localRepoPath, err = getLocalRepoPath()
		if err != nil {
			persistSyncResult("auto", fmt.Errorf("%s%w", text.repositoryError, err))
			return
		}
		action, err := automaticSavedVariablesActionWithExclusions(
			cfg.GamePath,
			localRepoPath,
			int64(MaxPushFileSizeMB)*1024*1024,
			syncExclusions{Paths: cfg.ExcludedFiles, IgnoreBak: cfg.IgnoreBak},
		)
		if err != nil {
			persistSyncResult("auto", fmt.Errorf("%s%w", text.checkGameFilesError, err))
			return
		}
		setProgress(0.5, true)

		switch action {
		case autoSyncPush:
			setStatus(text.gameSyncing)
			err = runPush(ctx, cfg, false)
			if err == nil {
				persistSyncResult("push", nil)
			} else {
				persistSyncResult("push", err)
			}
		case autoSyncPull:
			setStatus(text.backupCreating)
			err = runPull(ctx, cfg, false)
			if err == nil {
				persistSyncResult("pull", nil)
			} else {
				persistSyncResult("pull", err)
			}
		case autoSyncAlreadySynced:
			persistSyncResult("synced", nil)
		case autoSyncConflict:
			setStatus(text.statusConflict)
			fyne.Do(requestManualSyncChoice)
		}
	}

	var refreshStatusAndConnection func()
	refreshStatusAndConnection = func() {
		gamePath := strings.TrimSpace(gamePathEntry.Text)
		token := strings.TrimSpace(tokenEntry.Text)
		if gamePath == "" || token == "" || strings.TrimSpace(repoUrlEntry.Text) == "" {
			connectionLabel.SetText(text.connectionFill)
			setStatus(text.setupInstructions)
			return
		}
		url, urlErr := validateGitHubRepoURL(repoUrlEntry.Text)
		if urlErr != nil {
			connectionLabel.SetText(text.connectionError)
			setStatus(text.invalidRepoURL)
			return
		}
		select {
		case <-githubReady:
		default:
			connectionLabel.SetText(text.githubWaiting)
			setStatus(text.githubWaiting)
			return
		}

		go func() {
			isTokenOK := CheckTokenValid(token)
			isRepoOK := CheckRepoValid(url, token)
			fyne.Do(func() {
				if !isTokenOK || !isRepoOK {
					connectionLabel.SetText(text.connectionError)
					setStatus(text.syncUnavailable)
					return
				}
				connectionLabel.SetText(text.connectionConnected)
			})
			if !isTokenOK || !isRepoOK {
				return
			}

			if manualOperationPending.Load() {
				return
			}
			operationMu.Lock()
			if manualOperationPending.Load() {
				operationMu.Unlock()
				return
			}
			defer operationMu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			setBackgroundCancel(cancel)
			defer func() {
				cancel()
				clearBackgroundCancel()
			}()
			localRepoPath, err := getLocalRepoPath()
			if err != nil {
				setStatus(text.openRepoError + err.Error())
				return
			}
			st, err := getRepositoryStatusWithRetriesContext(
				ctx,
				localRepoPath,
				url,
				token,
				gitStartupAttempts,
				gitStartupRetryInterval,
			)
			if err != nil {
				if errors.Is(err, context.Canceled) && manualOperationPending.Load() {
					return
				}
				var repositoryErr *repositoryStatusError
				if errors.As(err, &repositoryErr) && repositoryErr.stage == "repository" {
					if isRepositoryTimeout(err) {
						setStatus(text.retryingConnection)
						time.AfterFunc(repositoryRetryInterval, func() { fyne.Do(refreshStatusAndConnection) })
						return
					}
					setStatus(text.openRepoError + err.Error())
					return
				}
				if isRepositoryTimeout(err) {
					setStatus(text.retryingConnection)
					time.AfterFunc(repositoryRetryInterval, func() { fyne.Do(refreshStatusAndConnection) })
					return
				}
				setStatus(text.compareError + err.Error())
				return
			}
			switch st {
			case RepoStatusCloudNewer:
				recordStatus(text.statusCloudNewer)
				refreshTrayStatus()
			case RepoStatusLocalNewer:
				recordStatus(text.statusLocalNewer)
				refreshTrayStatus()
			case RepoStatusConflict:
				recordStatus(text.statusConflict)
				refreshTrayStatus()
			case RepoStatusSynced:
				recordStatus(text.statusSynced)
				refreshTrayStatus()
			}
		}()
	}

	var checkTimer *time.Timer
	onFieldChanged := func(string) {
		if checkTimer != nil {
			checkTimer.Stop()
		}
		checkTimer = time.AfterFunc(600*time.Millisecond, func() {
			fyne.Do(refreshStatusAndConnection)
		})
	}
	repoUrlEntry.OnChanged = onFieldChanged
	tokenEntry.OnChanged = onFieldChanged

	browseBtn := widget.NewButton(text.browseButton, func() {
		dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
			if err == nil && uri != nil {
				gamePathEntry.SetText(uri.Path())
			}
		}, myWindow)
	})
	startMinimizedCheck := widget.NewCheck(text.startMinimized, func(checked bool) {
		configMu.Lock()
		config.StartMinimized = checked
		saveErr := saveConfig(config)
		configMu.Unlock()
		if saveErr != nil {
			setStatus(text.saveError + saveErr.Error())
		}
	})
	startMinimizedCheck.SetChecked(config.StartMinimized)
	autoSyncCheck = widget.NewCheck(text.autoSync, func(checked bool) {
		if autoSyncUpdating {
			return
		}
		if setAutoSyncEnabled != nil {
			setAutoSyncEnabled(checked)
		}
	})
	autoSyncUpdating = true
	autoSyncCheck.SetChecked(config.AutoSync)
	autoSyncUpdating = false
	autostartUpdating := false
	var autostartCheck *widget.Check
	autostartCheck = widget.NewCheck(text.autostart, func(checked bool) {
		if autostartUpdating {
			return
		}
		if err := setAutostart(checked); err != nil {
			autostartUpdating = true
			autostartCheck.SetChecked(!checked)
			autostartUpdating = false
			setStatus(text.autostartError + err.Error())
			return
		}

		configMu.Lock()
		previous := config.Autostart
		config.Autostart = checked
		saveErr := saveConfig(config)
		if saveErr != nil {
			config.Autostart = previous
		}
		configMu.Unlock()
		if saveErr != nil {
			rollbackErr := setAutostart(previous)
			autostartUpdating = true
			autostartCheck.SetChecked(previous)
			autostartUpdating = false
			if rollbackErr != nil {
				setStatus(text.saveError + saveErr.Error() + "; " + text.autostartError + rollbackErr.Error())
				return
			}
			setStatus(text.saveError + saveErr.Error())
		}
	})
	autostartCheck.SetChecked(config.Autostart)

	saveConfigBtn := widget.NewButton(text.refreshConfiguration, func() {
		cleanURL := strings.TrimSpace(repoUrlEntry.Text)
		if cleanURL != "" {
			normalizedURL, err := validateGitHubRepoURL(cleanURL)
			if err != nil {
				setStatus(text.invalidRepoURL)
				return
			}
			cleanURL = normalizedURL
			repoUrlEntry.SetText(cleanURL)
		}
		configMu.Lock()
		config.GamePath = strings.TrimSpace(gamePathEntry.Text)
		config.RepoURL = cleanURL
		config.GitHubToken = strings.TrimSpace(tokenEntry.Text)
		config.StartMinimized = startMinimizedCheck.Checked
		config.AutoSync = autoSyncCheck.Checked
		config.Autostart = autostartCheck.Checked
		saveErr := saveConfig(config)
		configMu.Unlock()
		if saveErr != nil {
			setStatus(text.saveError + saveErr.Error())
			return
		}
		setStatus(text.settingsSaved)
		refreshStatusAndConnection()
	})

	setOperationBusy := func(busy bool) {
		fyne.Do(func() {
			if busy {
				pullBtn.Disable()
				pushBtn.Disable()
				progressBarInfinite.Show()
			} else {
				pullBtn.Enable()
				pushBtn.Enable()
				progressBar.Hide()
				progressBarInfinite.Hide()
			}
		})
	}
	completeManualOperation := func(action string, err error) {
		persistSyncResult(action, err)
		if isRepositoryTimeout(err) {
			time.AfterFunc(repositoryRetryInterval, func() { fyne.Do(refreshStatusAndConnection) })
		}
		manualOperationPending.Store(false)
		setOperationBusy(false)
	}
	startManualOperation := func(action string) {
		if !manualOperationPending.CompareAndSwap(false, true) {
			return
		}
		cancelBackground()
		setOperationBusy(true)
		setStatus(text.manualWaiting)
		go func() {
			operationMu.Lock()
			defer operationMu.Unlock()
			cfg := getConfig()
			ctx := context.Background()
			var err error
			if action == "pull" {
				err = runPull(ctx, cfg, true)
			} else {
				err = runPush(ctx, cfg, true)
			}
			completeManualOperation(action, err)
		}()
	}
	requestManualSyncChoice = func() {
		var choiceDialog *dialog.CustomDialog
		pushChoice := widget.NewButton(text.pushButton, func() {
			choiceDialog.Hide()
			startManualOperation("push")
		})
		pullChoice := widget.NewButton(text.pullButton, func() {
			choiceDialog.Hide()
			startManualOperation("pull")
		})
		content := container.NewVBox(
			widget.NewLabel(text.syncChoicePrompt),
			container.NewGridWithColumns(2, pushChoice, pullChoice),
		)
		choiceDialog = dialog.NewCustom(text.syncChoiceTitle, text.cancelButton, content, myWindow)
		choiceDialog.Show()
	}
	pullBtn = widget.NewButton(text.pullButton, func() { startManualOperation("pull") })
	pushBtn = widget.NewButton(text.pushButton, func() { startManualOperation("push") })
	openBackupsButton := widget.NewButton(text.openBackups, func() {
		backupDir, err := getBackupDirectory()
		if err == nil {
			err = openBackupDirectory(backupDir)
		}
		if err != nil {
			setStatus(text.backupOpenError + err.Error())
		}
	})
	restoreBackupButton := widget.NewButton(text.restoreBackup, func() {
		fileDialog := dialog.NewFileOpen(func(reader fyne.URIReadCloser, err error) {
			if err != nil {
				setStatus(text.backupSelectError + err.Error())
				return
			}
			if reader == nil {
				return
			}
			archivePath := reader.URI().Path()
			if err := reader.Close(); err != nil {
				setStatus(text.backupSelectError + err.Error())
				return
			}
			dialog.ShowConfirm(text.restoreBackup, text.backupRestoreConfirm, func(confirmed bool) {
				if !confirmed {
					return
				}
				go func() {
					operationMu.Lock()
					err := requireGameStopped(isGameRunning)
					if err == nil {
						_, err = RestoreBackup(archivePath, getConfig().GamePath)
					}
					operationMu.Unlock()
					if err != nil {
						setStatus(text.backupWarning + err.Error())
						return
					}
					setStatus(text.backupRestoreSuccess)
				}()
			}, myWindow)
		}, myWindow)
		fileDialog.SetFilter(storage.NewExtensionFileFilter([]string{".zip"}))
		fileDialog.Show()
	})
	excludeFilesButton := widget.NewButton(text.excludeFilesButton, func() {
		cfg := getConfig()
		if cfg.GamePath == "" {
			setStatus(text.fieldsRequired)
			return
		}
		files, err := largeSyncFiles(cfg.GamePath, int64(LargeFileThresholdMB)*1024*1024)
		if err != nil {
			setStatus(text.gameReadError + err.Error())
			return
		}
		options := make(map[string]bool, len(files)+len(cfg.ExcludedFiles))
		for _, file := range files {
			options[filepath.ToSlash(file.Path)] = false
		}
		for _, path := range cfg.ExcludedFiles {
			options[filepath.ToSlash(path)] = true
		}
		paths := make([]string, 0, len(options))
		for path := range options {
			paths = append(paths, path)
		}
		sort.Strings(paths)

		checks := make(map[string]*widget.Check, len(paths))
		items := []fyne.CanvasObject{
			widget.NewLabel(text.excludeFilesDescription),
		}
		ignoreBakCheck := widget.NewCheck(text.ignoreBak, nil)
		ignoreBakCheck.SetChecked(cfg.IgnoreBak)
		items = append(items, ignoreBakCheck)
		if len(paths) == 0 {
			items = append(items, widget.NewLabel(text.noLargeFiles))
		}
		for _, path := range paths {
			check := widget.NewCheck(filepath.Base(path), nil)
			check.SetChecked(options[path])
			checks[path] = check
			items = append(items, check)
		}
		var customDialog *dialog.CustomDialog
		saveButton := widget.NewButton(text.saveExclusions, func() {
			excluded := make([]string, 0, len(checks))
			for path, check := range checks {
				if check.Checked {
					excluded = append(excluded, path)
				}
			}
			sort.Strings(excluded)
			configMu.Lock()
			previousFiles := config.ExcludedFiles
			previousIgnoreBak := config.IgnoreBak
			config.ExcludedFiles = excluded
			config.IgnoreBak = ignoreBakCheck.Checked
			saveErr := saveConfig(config)
			if saveErr != nil {
				config.ExcludedFiles = previousFiles
				config.IgnoreBak = previousIgnoreBak
			}
			configMu.Unlock()
			if saveErr != nil {
				setStatus(text.saveError + saveErr.Error())
				return
			}
			customDialog.Hide()
			setStatus(text.settingsSaved)
		})
		content := container.NewBorder(nil, saveButton, nil, nil, container.NewVScroll(container.NewVBox(items...)))
		customDialog = dialog.NewCustom(text.excludeFilesTitle, text.cancelButton, content, myWindow)
		customDialog.Resize(fyne.NewSize(620, 520))
		customDialog.Show()
	})

	showWindowItem := fyne.NewMenuItem(text.showWindow, func() {
		fyne.Do(myWindow.Show)
	})
	pushMenuItem := fyne.NewMenuItem(text.pushButton, func() { startManualOperation("push") })
	pullMenuItem := fyne.NewMenuItem(text.pullButton, func() { startManualOperation("pull") })
	trayAutoSyncItem = fyne.NewMenuItem(autoSyncMenuLabel(config.AutoSync, text.autoSync), func() {
		setAutoSyncEnabled(!getConfig().AutoSync)
	})
	aboutMenuItem := fyne.NewMenuItem(text.about, func() {
		repositoryURL, err := url.Parse("https://github.com/LipsOfJolie/wow-wtf-sync")
		if err != nil {
			setStatus(text.openRepoError + err.Error())
			return
		}
		if err := myApp.OpenURL(repositoryURL); err != nil {
			setStatus(text.openRepoError + err.Error())
		}
	})
	trayStatusItem = fyne.NewMenuItem(formatLastSync(config.LastSyncTime, config.LastSyncStatus, text), nil)
	trayStatusItem.Disabled = true
	quitMenuItem := fyne.NewMenuItem(text.quit, myApp.Quit)
	quitMenuItem.IsQuit = true
	trayMenu = fyne.NewMenu("WoWWTFSync",
		showWindowItem,
		pushMenuItem,
		pullMenuItem,
		trayAutoSyncItem,
		fyne.NewMenuItemSeparator(),
		trayStatusItem,
		fyne.NewMenuItemSeparator(),
		aboutMenuItem,
		fyne.NewMenuItemSeparator(),
		quitMenuItem,
	)
	setAutoSyncEnabled = func(enabled bool) {
		configMu.Lock()
		previous := config.AutoSync
		config.AutoSync = enabled
		saveErr := saveConfig(config)
		if saveErr != nil {
			config.AutoSync = previous
		}
		actual := config.AutoSync
		configMu.Unlock()

		fyne.Do(func() {
			autoSyncUpdating = true
			autoSyncCheck.SetChecked(actual)
			autoSyncUpdating = false
			trayAutoSyncItem.Label = autoSyncMenuLabel(actual, text.autoSync)
			trayMenu.Refresh()
		})
		if saveErr != nil {
			setStatus(text.saveError + saveErr.Error())
		}
	}
	if desktopApp, ok := myApp.(desktop.App); ok {
		desktopApp.SetSystemTrayMenu(trayMenu)
		desktopApp.SetSystemTrayWindow(myWindow)
	}
	var trayClickMu sync.Mutex
	var lastTrayClick time.Time
	systray.SetOnTapped(func() {
		trayClickMu.Lock()
		now := time.Now()
		doubleClick := !lastTrayClick.IsZero() && now.Sub(lastTrayClick) <= 500*time.Millisecond
		if doubleClick {
			lastTrayClick = time.Time{}
		} else {
			lastTrayClick = now
		}
		trayClickMu.Unlock()
		if doubleClick {
			fyne.Do(myWindow.Show)
		}
	})
	myWindow.SetCloseIntercept(myWindow.Hide)

	formContainer := container.NewVBox(
		widget.NewLabel(text.gamePathLabel),
		container.NewBorder(nil, nil, nil, browseBtn, gamePathEntry),
		widget.NewLabel(text.repoURLLabel),
		repoUrlEntry,
		widget.NewLabel(text.tokenLabel),
		tokenEntry,
		connectionLabel,
		container.NewVBox(startMinimizedCheck, autoSyncCheck, autostartCheck),
		saveConfigBtn,
		widget.NewSeparator(),
		statusLabel,
		copyStatusButton,
		container.NewStack(progressBar, progressBarInfinite),
		widget.NewSeparator(),
		container.NewGridWithColumns(2, pullBtn, pushBtn),
		excludeFilesButton,
		container.NewGridWithColumns(2, openBackupsButton, restoreBackupButton),
		widget.NewSeparator(),
	)
	myWindow.SetContent(formContainer)

	refreshStatusAndConnection()
	if configLoadError != nil && !errors.Is(configLoadError, os.ErrNotExist) {
		setStatus(text.loadConfigError + configLoadError.Error())
	}
	go monitorGitHubAvailability(
		getConfig,
		githubReady,
		func() { fyne.Do(refreshStatusAndConnection) },
		func() {
			fyne.Do(func() {
				connectionLabel.SetText(text.githubWaiting)
				setStatus(text.githubWaiting)
			})
		},
		isGitHubReachable,
	)
	go monitorAutoSyncWithProbe(getConfig, runAutomaticSync, setStatus, text, isGameRunning, config.AutoSync, githubReady)
	if config.StartMinimized {
		myApp.Run()
	} else {
		myWindow.ShowAndRun()
	}
}

func autoSyncMenuLabel(enabled bool, label string) string {
	if enabled {
		return "☑ " + label
	}
	return "☐ " + label
}

func formatLastSync(timestamp, status string, text uiText) string {
	if timestamp == "" || status == "" {
		return text.lastActivityNever
	}
	activityLabel := text.lastCheckLabel
	switch status {
	case text.lastPushSuccess, text.lastPullSuccess, "Успешный Push", "Успешный Pull", "Successful Push", "Successful Pull":
		activityLabel = text.lastSyncLabel
	}
	parsed, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return fmt.Sprintf("%s. %s%s", status, activityLabel, timestamp)
	}
	return fmt.Sprintf("%s. %s%s", status, activityLabel, parsed.Local().Format("02.01.2006 15:04"))
}

func formatStatusWithHistory(status, timestamp, lastStatus string, text uiText) string {
	if status == lastStatus && timestamp != "" {
		return formatLastSync(timestamp, lastStatus, text)
	}
	if timestamp == "" || lastStatus == "" {
		return status + "\n" + text.lastActivityNever
	}
	return status + "\n" + formatLastSync(timestamp, lastStatus, text)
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
