package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type backupEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type backupMetadata struct {
	Version             int      `json:"version"`
	Namespace           string   `json:"namespace"`
	CodexHome           string   `json:"codexHome"`
	TargetProvider      string   `json:"targetProvider"`
	CreatedAt           string   `json:"createdAt"`
	DbFiles             []string `json:"dbFiles"`
	ChangedSessionFiles int      `json:"changedSessionFiles"`
	GlobalStateIncluded bool     `json:"globalStateIncluded"`
}

type sessionBackupManifest struct {
	Version        int                         `json:"version"`
	Namespace      string                      `json:"namespace"`
	CodexHome      string                      `json:"codexHome"`
	TargetProvider string                      `json:"targetProvider"`
	CreatedAt      string                      `json:"createdAt"`
	Files          []sessionBackupManifestFile `json:"files"`
}

type sessionBackupManifestFile struct {
	Path              string `json:"path"`
	OriginalFirstLine string `json:"originalFirstLine"`
	OriginalSeparator string `json:"originalSeparator"`
}

func timestampSlug() string {
	now := time.Now().UTC()
	return now.Format("20060102T150405") + fmt.Sprintf("%09dZ", now.Nanosecond())
}

func copyIfPresent(source, destination string) (bool, error) {
	if !pathExists(source) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return false, err
	}
	input, err := os.Open(source)
	if err != nil {
		return false, err
	}
	defer input.Close()
	output, err := os.Create(destination)
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(output, input); err != nil {
		output.Close()
		return false, err
	}
	if err := output.Close(); err != nil {
		return false, err
	}
	return true, nil
}

func createBackup(codexHome, targetProvider string, changes []sessionChange, configPath, configBackupText string) (string, error) {
	backupRoot := defaultBackupRoot(codexHome)
	backupDir := filepath.Join(backupRoot, timestampSlug())
	dbDir := filepath.Join(backupDir, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return "", err
	}

	var copiedDbFiles []string
	for _, suffix := range []string{"", "-shm", "-wal"} {
		fileName := dbFileBasename + suffix
		source := filepath.Join(codexHome, fileName)
		fallback := filepath.Join(codexHome, "sqlite", fileName)
		dest := filepath.Join(dbDir, fileName)
		copied, err := copyIfPresent(source, dest)
		if err != nil {
			return "", err
		}
		if !copied {
			copied, err = copyIfPresent(fallback, dest)
			if err != nil {
				return "", err
			}
		}
		if copied {
			copiedDbFiles = append(copiedDbFiles, fileName)
		}
	}

	if configBackupText != "" {
		if err := os.WriteFile(filepath.Join(backupDir, "config.toml"), []byte(configBackupText), 0o644); err != nil {
			return "", err
		}
	} else {
		if _, err := copyIfPresent(configPath, filepath.Join(backupDir, "config.toml")); err != nil {
			return "", err
		}
	}

	globalStateIncluded, err := copyIfPresent(globalStatePath(codexHome), filepath.Join(backupDir, globalStateFileBasename))
	if err != nil {
		return "", err
	}

	createdAt := time.Now().UTC().Format(time.RFC3339)
	manifestFiles := make([]sessionBackupManifestFile, 0, len(changes))
	for _, change := range changes {
		manifestFiles = append(manifestFiles, sessionBackupManifestFile{
			Path:              change.Path,
			OriginalFirstLine: change.OriginalFirstLine,
			OriginalSeparator: change.OriginalSeparator,
		})
	}
	manifest := sessionBackupManifest{
		Version:        1,
		Namespace:      backupNamespace,
		CodexHome:      codexHome,
		TargetProvider: targetProvider,
		CreatedAt:      createdAt,
		Files:          manifestFiles,
	}
	manifestData, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(backupDir, "session-meta-backup.json"), manifestData, 0o644); err != nil {
		return "", err
	}

	metadata := backupMetadata{
		Version:             1,
		Namespace:           backupNamespace,
		CodexHome:           codexHome,
		TargetProvider:      targetProvider,
		CreatedAt:           createdAt,
		DbFiles:             copiedDbFiles,
		ChangedSessionFiles: len(changes),
		GlobalStateIncluded: globalStateIncluded,
	}
	metadataData, _ := json.MarshalIndent(metadata, "", "  ")
	if err := os.WriteFile(filepath.Join(backupDir, "metadata.json"), metadataData, 0o644); err != nil {
		return "", err
	}
	return backupDir, nil
}

func updateSessionBackupManifest(backupDir string, changes []sessionChange) error {
	manifestPath := filepath.Join(backupDir, "session-meta-backup.json")
	metadataPath := filepath.Join(backupDir, "metadata.json")

	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	var manifest sessionBackupManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return err
	}
	manifest.Files = make([]sessionBackupManifestFile, 0, len(changes))
	for _, change := range changes {
		manifest.Files = append(manifest.Files, sessionBackupManifestFile{
			Path:              change.Path,
			OriginalFirstLine: change.OriginalFirstLine,
			OriginalSeparator: change.OriginalSeparator,
		})
	}
	updatedManifest, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(manifestPath, updatedManifest, 0o644); err != nil {
		return err
	}

	metadataData, err := os.ReadFile(metadataPath)
	if err != nil {
		return err
	}
	var metadata backupMetadata
	if err := json.Unmarshal(metadataData, &metadata); err != nil {
		return err
	}
	metadata.ChangedSessionFiles = len(changes)
	updatedMetadata, _ := json.MarshalIndent(metadata, "", "  ")
	return os.WriteFile(metadataPath, updatedMetadata, 0o644)
}

func getBackupSummary(codexHome string) (BackupSummary, error) {
	backups, err := listManagedBackupDirectories(defaultBackupRoot(codexHome))
	if err != nil {
		return BackupSummary{}, err
	}
	var total int64
	for _, backup := range backups {
		size, err := directorySize(backup.Path)
		if err != nil {
			return BackupSummary{}, err
		}
		total += size
	}
	return BackupSummary{Count: len(backups), TotalBytes: total}, nil
}

func pruneBackups(codexHome string, keepCount int) (PruneResult, error) {
	if keepCount < 0 {
		return PruneResult{}, errors.New("keep must be a non-negative integer")
	}
	backupRoot := defaultBackupRoot(codexHome)
	backups, err := listManagedBackupDirectories(backupRoot)
	if err != nil {
		return PruneResult{}, err
	}
	var freed int64
	deleted := 0
	if len(backups) > keepCount {
		for _, backup := range backups[keepCount:] {
			size, err := directorySize(backup.Path)
			if err == nil {
				freed += size
			}
			if err := os.RemoveAll(backup.Path); err == nil {
				deleted++
			}
		}
	}
	return PruneResult{
		BackupRoot:     backupRoot,
		DeletedCount:   deleted,
		RemainingCount: len(backups) - deleted,
		FreedBytes:     freed,
	}, nil
}

func restoreBackup(backupDir, codexHome string) (map[string]any, error) {
	metadataData, err := os.ReadFile(filepath.Join(backupDir, "metadata.json"))
	if err != nil {
		return nil, err
	}
	var metadata backupMetadata
	if err := json.Unmarshal(metadataData, &metadata); err != nil {
		return nil, err
	}
	if metadata.CodexHome != codexHome {
		return nil, fmt.Errorf("backup was created for %s, not %s", metadata.CodexHome, codexHome)
	}

	var manifest sessionBackupManifest
	if _, err := os.Stat(filepath.Join(backupDir, "session-meta-backup.json")); err == nil {
		manifestData, err := os.ReadFile(filepath.Join(backupDir, "session-meta-backup.json"))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(manifestData, &manifest); err != nil {
			return nil, err
		}
	}

	if _, err := copyIfPresent(filepath.Join(backupDir, "config.toml"), filepath.Join(codexHome, "config.toml")); err != nil {
		return nil, err
	}

	if metadata.GlobalStateIncluded {
		if _, err := copyIfPresent(filepath.Join(backupDir, globalStateFileBasename), globalStatePath(codexHome)); err != nil {
			return nil, err
		}
	} else {
		_ = os.Remove(globalStatePath(codexHome))
	}

	backedUpFiles := map[string]bool{}
	for _, fileName := range metadata.DbFiles {
		backedUpFiles[fileName] = true
	}
	for _, suffix := range []string{"", "-shm", "-wal"} {
		fileName := dbFileBasename + suffix
		if !backedUpFiles[fileName] {
			_ = os.Remove(filepath.Join(codexHome, "sqlite", fileName))
			_ = os.Remove(filepath.Join(codexHome, fileName))
		}
	}
	for _, fileName := range metadata.DbFiles {
		source := filepath.Join(backupDir, "db", fileName)
		if _, err := copyIfPresent(source, filepath.Join(codexHome, "sqlite", fileName)); err != nil {
			return nil, err
		}
		if _, err := copyIfPresent(source, filepath.Join(codexHome, fileName)); err != nil {
			return nil, err
		}
	}

	for _, entry := range manifest.Files {
		headerOnly := entry.OriginalSeparator == ""
		if err := rewriteFirstLineAt(entry.Path, entry.OriginalFirstLine, entry.OriginalSeparator, headerOnly); err != nil {
			return nil, err
		}
	}

	result := map[string]any{
		"codexHome":      metadata.CodexHome,
		"targetProvider": metadata.TargetProvider,
	}
	return result, nil
}

func listManagedBackupDirectories(backupRoot string) ([]backupEntry, error) {
	entries, err := os.ReadDir(backupRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return []backupEntry{}, nil
		}
		return nil, err
	}
	var backups []backupEntry
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		fullPath := filepath.Join(backupRoot, entry.Name())
		if !isManagedBackupDirectory(fullPath) {
			continue
		}
		size, _ := directorySize(fullPath)
		backups = append(backups, backupEntry{Name: entry.Name(), Path: fullPath, Size: size})
	}
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].Name > backups[j].Name
	})
	return backups, nil
}

func isManagedBackupDirectory(backupDir string) bool {
	data, err := os.ReadFile(filepath.Join(backupDir, "metadata.json"))
	if err != nil {
		return false
	}
	var metadata backupMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return false
	}
	return metadata.Namespace == backupNamespace
}

func directorySize(directory string) (int64, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var total int64
	for _, entry := range entries {
		fullPath := filepath.Join(directory, entry.Name())
		if entry.IsDir() {
			size, err := directorySize(fullPath)
			if err != nil {
				return 0, err
			}
			total += size
			continue
		}
		if info, err := entry.Info(); err == nil {
			total += info.Size()
		}
	}
	return total, nil
}

func backupNameSlug() string {
	return strings.ReplaceAll(timestampSlug(), " ", "")
}
