package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type storedConfig struct {
	GamePath        string   `json:"game_path"`
	RepoURL         string   `json:"repo_url"`
	GitHubToken     string   `json:"github_token,omitempty"`
	EncryptedToken  string   `json:"github_token_encrypted,omitempty"`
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

func getConfigPath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("determine user configuration directory: %w", err)
	}
	return filepath.Join(configDir, "WoWWTFSync", ConfigFileName), nil
}

func legacyConfigPath() (string, error) {
	executablePath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("determine application directory: %w", err)
	}
	return filepath.Join(filepath.Dir(executablePath), ConfigFileName), nil
}

func loadConfig() (*Config, error) {
	configPath, err := getConfigPath()
	if err != nil {
		return nil, err
	}
	if err := rejectUnsafePathComponents(configPath); err != nil {
		return nil, fmt.Errorf("unsafe configuration path: %w", err)
	}
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		oldPath, pathErr := legacyConfigPath()
		if pathErr != nil {
			return nil, pathErr
		}
		if err := rejectUnsafePathComponents(oldPath); err != nil {
			return nil, fmt.Errorf("unsafe legacy configuration path: %w", err)
		}
		data, err = os.ReadFile(oldPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		if err != nil {
			return nil, fmt.Errorf("read legacy configuration: %w", err)
		}
		config, decodeErr := decodeConfig(data, unprotectSecret, true)
		if decodeErr != nil {
			return nil, decodeErr
		}
		if err := saveConfig(config); err != nil {
			return config, fmt.Errorf("migrate configuration to user profile: %w", err)
		}
		if err := os.Remove(oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return config, fmt.Errorf("remove legacy configuration after migration: %w", err)
		}
		return config, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read configuration: %w", err)
	}
	return decodeConfig(data, unprotectSecret, false)
}

func decodeConfig(data []byte, unprotect func(string) (string, error), allowLegacyToken bool) (*Config, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var stored storedConfig
	if err := decoder.Decode(&stored); err != nil {
		return nil, fmt.Errorf("decode configuration: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("configuration contains trailing data")
	}

	token := stored.GitHubToken
	if stored.EncryptedToken != "" {
		if token != "" {
			return nil, errors.New("configuration contains both plaintext and encrypted GitHub tokens")
		}
		decrypted, err := unprotect(stored.EncryptedToken)
		if err != nil {
			return nil, fmt.Errorf("decrypt stored GitHub token: %w", err)
		}
		token = decrypted
	} else if token != "" && !allowLegacyToken {
		return nil, errors.New("configuration contains an unencrypted GitHub token")
	}
	lastCheckTime := stored.LastCheckTime
	lastCheckStatus := stored.LastCheckStatus
	if lastCheckTime == "" && stored.LastSyncTime != "" {
		lastCheckTime = stored.LastSyncTime
		lastCheckStatus = stored.LastSyncStatus
		if stored.LastSyncStatus == "Успешный Push" || stored.LastSyncStatus == "Успешный Pull" ||
			stored.LastSyncStatus == "Successful Push" || stored.LastSyncStatus == "Successful Pull" ||
			stored.LastSyncStatus == "Push" || stored.LastSyncStatus == "Pull" {
			lastCheckStatus = ""
		}
	}
	syncTime := stored.LastSyncTime
	syncStatus := stored.LastSyncStatus
	if syncStatus == "Проверка завершена: синхронизация не потребовалась" ||
		syncStatus == "Check complete: no synchronization was needed" ||
		syncStatus == "" {
		syncTime = ""
		syncStatus = ""
	}
	return &Config{
		GamePath:        stored.GamePath,
		RepoURL:         stored.RepoURL,
		GitHubToken:     token,
		StartMinimized:  stored.StartMinimized,
		AutoSync:        stored.AutoSync,
		Autostart:       stored.Autostart,
		LastSyncTime:    syncTime,
		LastSyncStatus:  syncStatus,
		LastCheckTime:   lastCheckTime,
		LastCheckStatus: lastCheckStatus,
		ExcludedFiles:   append([]string(nil), stored.ExcludedFiles...),
		IgnoreBak:       stored.IgnoreBak,
	}, nil
}

func saveConfig(config *Config) error {
	configPath, err := getConfigPath()
	if err != nil {
		return err
	}
	data, err := marshalConfig(config, protectSecret)
	if err != nil {
		return err
	}
	if err := writeFileAtomically(configPath, data, 0o600); err != nil {
		return fmt.Errorf("write configuration: %w", err)
	}
	return nil
}

func marshalConfig(config *Config, protect func(string) (string, error)) ([]byte, error) {
	var encryptedToken string
	if config.GitHubToken != "" {
		var err error
		encryptedToken, err = protect(config.GitHubToken)
		if err != nil {
			return nil, fmt.Errorf("encrypt GitHub token: %w", err)
		}
	}

	data, err := json.MarshalIndent(storedConfig{
		GamePath:        config.GamePath,
		RepoURL:         config.RepoURL,
		EncryptedToken:  encryptedToken,
		StartMinimized:  config.StartMinimized,
		AutoSync:        config.AutoSync,
		Autostart:       config.Autostart,
		LastSyncTime:    config.LastSyncTime,
		LastSyncStatus:  config.LastSyncStatus,
		LastCheckTime:   config.LastCheckTime,
		LastCheckStatus: config.LastCheckStatus,
		ExcludedFiles:   append([]string(nil), config.ExcludedFiles...),
		IgnoreBak:       config.IgnoreBak,
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode configuration: %w", err)
	}
	data = append(data, '\n')
	return data, nil
}

func writeFileAtomically(path string, data []byte, mode os.FileMode) (returnErr error) {
	return writeAtomically(path, mode, false, func(writer io.Writer) error {
		written, err := writer.Write(data)
		if err != nil {
			return err
		}
		if written != len(data) {
			return io.ErrShortWrite
		}
		return nil
	})
}
