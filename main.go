package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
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
	GamePath        string   `json:"game_path"`
	RepoURL         string   `json:"repo_url"`
	GitHubToken     string   `json:"github_token"`
	StartMinimized  bool     `json:"start_minimized"`
	AutoSync        bool     `json:"auto_sync"`
	Autostart       bool     `json:"autostart"`
	LastSyncTime    string   `json:"last_sync_time,omitempty"`
	LastSyncStatus  string   `json:"last_sync_status,omitempty"`
	LastCheckTime   string   `json:"last_check_time,omitempty"`
	LastCheckStatus string   `json:"last_check_status,omitempty"`
	ExcludedFiles   []string `json:"excluded_files,omitempty"`
	IgnoreBak       bool     `json:"ignore_bak,omitempty"`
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
	var statusRefreshID atomic.Uint64
	var statusRefreshMu sync.Mutex
	var cancelStatusRefresh context.CancelFunc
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
		config.LastCheckTime,
		config.LastCheckStatus,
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
			statusLabel.SetText(formatStatusWithHistory(status, cfg.LastCheckTime, cfg.LastCheckStatus, cfg.LastSyncTime, cfg.LastSyncStatus, text))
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
	recordCheckStatus := func(status string) {
		now := time.Now()
		configMu.Lock()
		config.LastCheckTime = now.Format(time.RFC3339)
		config.LastCheckStatus = status
		saveErr := saveConfig(config)
		savedConfig := *config
		configMu.Unlock()

		fyne.Do(func() {
			statusLabel.SetText(formatStatusWithHistory(status, savedConfig.LastCheckTime, savedConfig.LastCheckStatus, savedConfig.LastSyncTime, savedConfig.LastSyncStatus, text))
			if saveErr != nil {
				statusLabel.SetText(formatStatusWithHistory(text.saveError+saveErr.Error(), savedConfig.LastCheckTime, savedConfig.LastCheckStatus, savedConfig.LastSyncTime, savedConfig.LastSyncStatus, text))
			}
		})
	}
	recordSyncStatus := func(status string) {
		now := time.Now()
		configMu.Lock()
		config.LastSyncTime = now.Format(time.RFC3339)
		config.LastSyncStatus = status
		config.LastCheckTime = now.Format(time.RFC3339)
		config.LastCheckStatus = text.statusSynced
		saveErr := saveConfig(config)
		savedConfig := *config
		configMu.Unlock()

		fyne.Do(func() {
			statusLabel.SetText(formatStatusWithHistory(status, savedConfig.LastCheckTime, savedConfig.LastCheckStatus, savedConfig.LastSyncTime, savedConfig.LastSyncStatus, text))
			if saveErr != nil {
				statusLabel.SetText(formatStatusWithHistory(text.saveError+saveErr.Error(), savedConfig.LastCheckTime, savedConfig.LastCheckStatus, savedConfig.LastSyncTime, savedConfig.LastSyncStatus, text))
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
			trayStatusItem.Label = formatStatusSummary(cfg.LastCheckTime, cfg.LastCheckStatus, cfg.LastSyncTime, cfg.LastSyncStatus, text)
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
			if action == "push" || action == "pull" {
				recordSyncStatus(resultText)
			} else {
				recordCheckStatus(resultText)
			}
			refreshTrayStatus()
		} else {
			recordCheckStatus(resultText)
			refreshTrayStatus()
		}
		if err != nil {
			cfg := getConfig()
			myApp.SendNotification(fyne.NewNotification("WoWWTFSync", notification+"\n"+formatStatusSummary(cfg.LastCheckTime, cfg.LastCheckStatus, cfg.LastSyncTime, cfg.LastSyncStatus, text)))
		} else {
			cfg := getConfig()
			myApp.SendNotification(fyne.NewNotification("WoWWTFSync", formatStatusSummary(cfg.LastCheckTime, cfg.LastCheckStatus, cfg.LastSyncTime, cfg.LastSyncStatus, text)))
		}
	}

	// All repository operations use the same lock because the worktree is shared.
	syncOperations := syncService{
		text:                     text,
		setStatus:                setStatus,
		setProgress:              setProgress,
		setProgressIndeterminate: setProgressIndeterminate,
		isGameRunning:            isGameRunning,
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
			if isRepositoryTimeout(err) {
				setStatus(text.retryingConnection)
				time.AfterFunc(repositoryRetryInterval, func() {
					if getConfig().AutoSync {
						go runAutomaticSync()
					}
				})
				return
			}
			var repositoryErr *repositoryStatusError
			if errors.As(err, &repositoryErr) && repositoryErr.stage == "repository" {
				persistSyncResult("auto", fmt.Errorf("%s%w", text.repositoryError, err))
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
			err = syncOperations.push(ctx, cfg, false)
			if err == nil {
				persistSyncResult("push", nil)
			} else {
				persistSyncResult("push", err)
			}
		case autoSyncPull:
			setStatus(text.backupCreating)
			err = syncOperations.pull(ctx, cfg, false)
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
		refreshID := statusRefreshID.Add(1)
		statusRefreshMu.Lock()
		if cancelStatusRefresh != nil {
			cancelStatusRefresh()
			cancelStatusRefresh = nil
		}
		statusRefreshMu.Unlock()

		updateRefreshUI := func(connection, status string) {
			fyne.Do(func() {
				if statusRefreshID.Load() != refreshID {
					return
				}
				if connection != "" {
					connectionLabel.SetText(connection)
				}
				if status != "" {
					cfg := getConfig()
					statusLabel.SetText(formatStatusWithHistory(status, cfg.LastCheckTime, cfg.LastCheckStatus, cfg.LastSyncTime, cfg.LastSyncStatus, text))
				}
			})
		}

		gamePath := strings.TrimSpace(gamePathEntry.Text)
		token := strings.TrimSpace(tokenEntry.Text)
		if gamePath == "" || token == "" || strings.TrimSpace(repoUrlEntry.Text) == "" {
			updateRefreshUI(text.connectionFill, text.setupInstructions)
			return
		}
		url, urlErr := validateGitHubRepoURL(repoUrlEntry.Text)
		if urlErr != nil {
			updateRefreshUI(text.connectionError, text.invalidRepoURL)
			return
		}
		select {
		case <-githubReady:
		default:
			updateRefreshUI(text.githubWaiting, text.githubWaiting)
			return
		}

		updateRefreshUI(text.connectionChecking, "")
		ctx, cancel := context.WithCancel(context.Background())
		statusRefreshMu.Lock()
		if statusRefreshID.Load() != refreshID {
			statusRefreshMu.Unlock()
			cancel()
			return
		}
		cancelStatusRefresh = cancel
		statusRefreshMu.Unlock()

		go func() {
			defer cancel()
			defer func() {
				statusRefreshMu.Lock()
				if statusRefreshID.Load() == refreshID {
					cancelStatusRefresh = nil
				}
				statusRefreshMu.Unlock()
			}()
			if err := CheckRepositoryAccessContext(ctx, url, token); err != nil {
				if ctx.Err() == nil {
					updateRefreshUI(text.connectionError, text.syncUnavailable)
				}
				return
			}

			updateRefreshUI(text.connectionConnected, "")
			if manualOperationPending.Load() || statusRefreshID.Load() != refreshID {
				return
			}
			operationMu.Lock()
			if manualOperationPending.Load() || ctx.Err() != nil || statusRefreshID.Load() != refreshID {
				operationMu.Unlock()
				return
			}
			defer operationMu.Unlock()
			setBackgroundCancel(cancel)
			defer func() {
				clearBackgroundCancel()
			}()
			localRepoPath, err := getLocalRepoPath()
			if err != nil {
				updateRefreshUI("", text.openRepoError+err.Error())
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
				if statusRefreshID.Load() != refreshID {
					return
				}
				if isRepositoryTimeout(err) {
					updateRefreshUI(text.githubWaiting, text.retryingConnection)
					time.AfterFunc(repositoryRetryInterval, func() { fyne.Do(refreshStatusAndConnection) })
					return
				}
				var repositoryErr *repositoryStatusError
				if errors.As(err, &repositoryErr) && repositoryErr.stage == "repository" {
					updateRefreshUI(text.connectionError, text.openRepoError+err.Error())
					return
				}
				updateRefreshUI(text.connectionError, text.compareError+err.Error())
				return
			}
			if statusRefreshID.Load() != refreshID {
				return
			}
			switch st {
			case RepoStatusCloudNewer:
				recordCheckStatus(text.statusCloudNewer)
				refreshTrayStatus()
			case RepoStatusLocalNewer:
				recordCheckStatus(text.statusLocalNewer)
				refreshTrayStatus()
			case RepoStatusConflict:
				recordCheckStatus(text.statusConflict)
				refreshTrayStatus()
			case RepoStatusSynced:
				recordCheckStatus(text.statusSynced)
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
		statusRefreshID.Add(1)
		statusRefreshMu.Lock()
		if cancelStatusRefresh != nil {
			cancelStatusRefresh()
			cancelStatusRefresh = nil
		}
		statusRefreshMu.Unlock()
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
				err = syncOperations.pull(ctx, cfg, true)
			} else {
				err = syncOperations.push(ctx, cfg, true)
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
	trayStatusItem = fyne.NewMenuItem(formatStatusSummary(config.LastCheckTime, config.LastCheckStatus, config.LastSyncTime, config.LastSyncStatus, text), nil)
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
		return text.lastSyncNever
	}
	parsed, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return text.lastSyncLabel + status + " " + timestamp
	}
	return text.lastSyncLabel + status + " " + parsed.Local().Format("02.01.2006 15:04")
}

func formatStatusSummary(checkTimestamp, checkStatus, syncTimestamp, syncStatus string, text uiText) string {
	checkLine := text.lastCheckNever
	if checkTimestamp != "" {
		parsed, err := time.Parse(time.RFC3339, checkTimestamp)
		if err != nil {
			checkLine = text.lastCheckLabel + checkTimestamp
		} else {
			checkLine = text.lastCheckLabel + parsed.Local().Format("02.01.2006 15:04")
		}
	}
	return checkLine + "\n" + formatLastSync(syncTimestamp, syncStatus, text)
}

func formatStatusWithHistory(status, checkTimestamp, checkStatus, syncTimestamp, syncStatus string, text uiText) string {
	if status == checkStatus && checkTimestamp != "" {
		return formatStatusSummary(checkTimestamp, checkStatus, syncTimestamp, syncStatus, text)
	}
	if status == syncStatus && syncTimestamp != "" {
		return formatStatusSummary(checkTimestamp, checkStatus, syncTimestamp, syncStatus, text)
	}
	return status + "\n" + formatStatusSummary(checkTimestamp, checkStatus, syncTimestamp, syncStatus, text)
}
