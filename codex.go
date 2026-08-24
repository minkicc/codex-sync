package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	defaultProvider               = "openai"
	defaultBackupRetention        = 5
	lockName                      = "threadkeeper.lock"
	backupNamespace               = "threadkeeper"
	dbFileBasename                = "state_5.sqlite"
	globalStateFileBasename       = ".codex-global-state.json"
	pinnedSidebarProjectsBasename = "threadkeeper-sidebar-projects.json"
)

var sessionDirs = []string{"sessions", "archived_sessions"}

type ProviderCounts struct {
	Sessions         map[string]int `json:"sessions"`
	ArchivedSessions map[string]int `json:"archived_sessions"`
}

type BackupSummary struct {
	Count      int   `json:"count"`
	TotalBytes int64 `json:"total_bytes"`
}

type Status struct {
	CodexHome               string          `json:"codex_home"`
	CurrentProvider         string          `json:"current_provider"`
	CurrentProviderImplicit bool            `json:"current_provider_implicit"`
	ConfiguredProviders     []string        `json:"configured_providers"`
	RolloutCounts           ProviderCounts  `json:"rollout_counts"`
	SQLiteCounts            *ProviderCounts `json:"sqlite_counts"`
	BackupRoot              string          `json:"backup_root"`
	BackupSummary           BackupSummary   `json:"backup_summary"`
}

type SyncRequest struct {
	Provider              string `json:"provider"`
	KeepCount             *int   `json:"keep_count"`
	RestorePinnedProjects bool   `json:"restore_pinned_projects"`
	CodexHome             string `json:"codex_home"`
}

type PruneResult struct {
	BackupRoot     string `json:"backup_root"`
	DeletedCount   int    `json:"deleted_count"`
	RemainingCount int    `json:"remaining_count"`
	FreedBytes     int64  `json:"freed_bytes"`
}

type SyncResult struct {
	CodexHome                           string       `json:"codex_home"`
	TargetProvider                      string       `json:"target_provider"`
	PreviousProvider                    string       `json:"previous_provider"`
	BackupDir                           string       `json:"backup_dir"`
	BackupDurationMs                    int64        `json:"backup_duration_ms"`
	ChangedSessionFiles                 int          `json:"changed_session_files"`
	AddedSidebarProjects                int          `json:"added_sidebar_projects"`
	RestoredPinnedSidebarProjects       int          `json:"restored_pinned_sidebar_projects"`
	SkippedMissingPinnedSidebarProjects int          `json:"skipped_missing_pinned_sidebar_projects"`
	AddedThreadWorkspaceHints           int          `json:"added_thread_workspace_hints"`
	NormalizedThreadWorkspaceHints      int          `json:"normalized_thread_workspace_hints"`
	SkippedLockedRolloutFiles           []string     `json:"skipped_locked_rollout_files"`
	SQLiteRowsUpdated                   int          `json:"sqlite_rows_updated"`
	SQLiteLocationRowsUpdated           int          `json:"sqlite_location_rows_updated"`
	SQLiteRowsInserted                  int          `json:"sqlite_rows_inserted"`
	SQLiteCwdRowsUpdated                int          `json:"sqlite_cwd_rows_updated"`
	SQLiteUserEventRowsUpdated          int          `json:"sqlite_user_event_rows_updated"`
	SQLitePresent                       bool         `json:"sqlite_present"`
	AutoPruneResult                     *PruneResult `json:"auto_prune_result,omitempty"`
	AutoPruneWarning                    string       `json:"auto_prune_warning,omitempty"`
}

type Service struct{}

func DefaultCodexHome() string {
	if value := strings.TrimSpace(os.Getenv("CODEX_HOME")); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".codex")
}

func defaultBackupRoot(codexHome string) string {
	return filepath.Join(codexHome, "backups_state", backupNamespace)
}

func pinnedSidebarProjectsPath(codexHome string) string {
	return filepath.Join(codexHome, pinnedSidebarProjectsBasename)
}

func normalizeCodexHome(explicit string) (string, error) {
	value := strings.TrimSpace(explicit)
	if value == "" {
		value = DefaultCodexHome()
	}
	abs, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	return abs, nil
}

func ensureCodexHome(codexHome string) error {
	info, err := os.Stat(codexHome)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", codexHome)
	}
	return nil
}

func (s *Service) Status(codexHome string) (Status, error) {
	home, err := normalizeCodexHome(codexHome)
	if err != nil {
		return Status{}, err
	}
	if err := ensureCodexHome(home); err != nil {
		return Status{}, err
	}

	configText, err := readConfigText(home)
	if err != nil {
		return Status{}, err
	}
	current := currentProviderFromConfig(configText)
	configured := listConfiguredProviderIds(configText)
	_, counts, err := scanSessions(home, "", true)
	if err != nil {
		return Status{}, err
	}
	sqliteCounts, err := readSQLiteProviderCounts(home)
	if err != nil {
		return Status{}, err
	}
	backupSummary, err := getBackupSummary(home)
	if err != nil {
		return Status{}, err
	}

	return Status{
		CodexHome:               home,
		CurrentProvider:         current.Provider,
		CurrentProviderImplicit: current.Implicit,
		ConfiguredProviders:     configured,
		RolloutCounts:           counts,
		SQLiteCounts:            sqliteCounts,
		BackupRoot:              defaultBackupRoot(home),
		BackupSummary:           backupSummary,
	}, nil
}

func (s *Service) Sync(req SyncRequest) (SyncResult, error) {
	return s.SyncWithProgress(req, nil)
}

func (s *Service) SyncWithProgress(req SyncRequest, onProgress func(string)) (SyncResult, error) {
	progress := func(line string) {
		if onProgress != nil {
			onProgress(line)
		}
	}

	home, err := normalizeCodexHome(req.CodexHome)
	if err != nil {
		return SyncResult{}, err
	}
	if err := ensureCodexHome(home); err != nil {
		return SyncResult{}, err
	}

	keep := defaultBackupRetention
	if req.KeepCount != nil {
		keep = *req.KeepCount
	}
	if keep < 1 {
		return SyncResult{}, errors.New("keep_count must be greater than or equal to 1")
	}

	configPath := filepath.Join(home, "config.toml")
	configText, err := readConfigText(home)
	if err != nil {
		return SyncResult{}, err
	}
	current := currentProviderFromConfig(configText)
	target := strings.TrimSpace(req.Provider)
	if target == "" {
		target = current.Provider
	}
	if target == "" {
		target = defaultProvider
	}

	release, err := acquireLock(home, "sync")
	if err != nil {
		return SyncResult{}, err
	}
	defer release()

	var backupDir string
	var backupDurationMs int64
	var appliedChanges []sessionChange
	var sidebarSnapshot *sidebarSyncResult
	var sidebarModified bool

	cleanup := func(originalErr error) error {
		var restoreErrors []string
		if sidebarModified && sidebarSnapshot != nil {
			if err := restoreGlobalStateSnapshot(sidebarSnapshot); err != nil {
				restoreErrors = append(restoreErrors, "global state restore error: "+err.Error())
			}
		}
		if len(appliedChanges) > 0 {
			if err := restoreSessionChanges(appliedChanges); err != nil {
				restoreErrors = append(restoreErrors, "rollout restore error: "+err.Error())
			}
		}
		if len(restoreErrors) > 0 {
			return fmt.Errorf("failed to restore sync side effects after error. Original error: %v. %s", originalErr, strings.Join(restoreErrors, " "))
		}
		return originalErr
	}

	progress("[1/7] Scanning rollout files...")
	changes, _, err := scanSessions(home, target, false)
	if err != nil {
		return SyncResult{}, err
	}

	progress("[2/7] Checking locked rollout files...")
	writableChanges, lockedChanges := splitLockedSessionChanges(changes)
	skippedLocked := append([]string{}, lockedChanges...)

	if _, err := assertSQLiteWritable(home); err != nil {
		return SyncResult{}, err
	}

	progress("[3/7] Creating backup...")
	started := nowMillis()
	backupDir, err = createBackup(home, target, writableChanges, configPath, "")
	if err != nil {
		return SyncResult{}, err
	}
	backupDurationMs = nowMillis() - started
	progress(fmt.Sprintf("    Backup created in %d ms: %s", backupDurationMs, backupDir))

	var pinned []string
	if req.RestorePinnedProjects {
		pinnedProjects, err := readPinnedProjects(home)
		if err != nil {
			return SyncResult{}, cleanup(err)
		}
		pinned = pinnedProjects.Projects
	}

	progress("[4/7] Updating SQLite...")
	sqliteResult, err := updateSQLiteProvider(home, target, func(partial sqliteUpdateResult) error {
		progress("[5/7] Rewriting rollout files...")
		applied, skipped := applySessionChanges(writableChanges)
		appliedChanges = applied
		skippedLocked = append(skippedLocked, skipped...)
		if len(applied) > 0 {
			if err := updateSessionBackupManifest(backupDir, applied); err != nil {
				return err
			}
		}

		progress("[6/7] Syncing sidebar projects...")
		sidebar, err := syncSidebarProjects(home, partial.ProjectPaths, partial.ThreadWorkspaceHints, pinned)
		if err != nil {
			return err
		}
		if sidebar.Modified {
			sidebarModified = true
			sidebarSnapshot = sidebar
		}
		return nil
	})
	if err != nil {
		return SyncResult{}, cleanup(err)
	}

	progress("[7/7] Cleaning backups...")
	var autoPrune *PruneResult
	var autoPruneWarning string
	if pruned, err := pruneBackups(home, keep); err != nil {
		autoPruneWarning = "automatic backup cleanup failed: " + err.Error()
	} else {
		autoPrune = &pruned
	}

	skippedLocked = dedupeStrings(skippedLocked)
	return SyncResult{
		CodexHome:                           home,
		TargetProvider:                      target,
		PreviousProvider:                    current.Provider,
		BackupDir:                           backupDir,
		BackupDurationMs:                    backupDurationMs,
		ChangedSessionFiles:                 len(appliedChanges),
		AddedSidebarProjects:                sidebarSnapshotAddedCount(sidebarSnapshot),
		RestoredPinnedSidebarProjects:       sidebarSnapshotPinnedAddedCount(sidebarSnapshot),
		SkippedMissingPinnedSidebarProjects: sidebarSnapshotSkippedPinnedCount(sidebarSnapshot),
		AddedThreadWorkspaceHints:           sidebarSnapshotAddedHintCount(sidebarSnapshot),
		NormalizedThreadWorkspaceHints:      sidebarSnapshotNormalizedHintCount(sidebarSnapshot),
		SkippedLockedRolloutFiles:           skippedLocked,
		SQLiteRowsUpdated:                   sqliteResult.UpdatedRows,
		SQLiteLocationRowsUpdated:           sqliteResult.LocationRowsUpdated,
		SQLiteRowsInserted:                  sqliteResult.InsertedRows,
		SQLiteCwdRowsUpdated:                sqliteResult.CwdRowsUpdated,
		SQLiteUserEventRowsUpdated:          sqliteResult.UserEventRowsUpdated,
		SQLitePresent:                       sqliteResult.DatabasePresent,
		AutoPruneResult:                     autoPrune,
		AutoPruneWarning:                    autoPruneWarning,
	}, nil
}

func (s *Service) Switch(provider, codexHome string, keep int, restorePinned bool) (SyncResult, error) {
	return s.SwitchWithProgress(provider, codexHome, keep, restorePinned, nil)
}

func (s *Service) SwitchWithProgress(provider, codexHome string, keep int, restorePinned bool, onProgress func(string)) (SyncResult, error) {
	progress := func(line string) {
		if onProgress != nil {
			onProgress(line)
		}
	}

	provider = strings.TrimSpace(provider)
	if provider == "" {
		return SyncResult{}, errors.New("missing provider id")
	}
	home, err := normalizeCodexHome(codexHome)
	if err != nil {
		return SyncResult{}, err
	}
	if err := ensureCodexHome(home); err != nil {
		return SyncResult{}, err
	}

	configPath := filepath.Join(home, "config.toml")
	originalText, err := readConfigText(home)
	if err != nil {
		return SyncResult{}, err
	}
	if !configDeclaresProvider(originalText, provider) {
		return SyncResult{}, fmt.Errorf("provider %q is not available in config.toml; available: %s", provider, strings.Join(listConfiguredProviderIds(originalText), ", "))
	}

	progress(fmt.Sprintf("Updating config.toml root model_provider to %s...", provider))
	nextText := setRootProviderInConfigText(originalText, provider)
	if err := writeConfigText(configPath, nextText); err != nil {
		return SyncResult{}, err
	}

	keepCount := keep
	if keepCount < 1 {
		keepCount = defaultBackupRetention
	}
	result, err := s.SyncWithProgress(SyncRequest{
		Provider:              provider,
		KeepCount:             &keepCount,
		RestorePinnedProjects: restorePinned,
		CodexHome:             home,
	}, onProgress)
	if err != nil {
		_ = writeConfigText(configPath, originalText)
		return SyncResult{}, err
	}
	return result, nil
}

func (s *Service) Restore(backupDir, codexHome string) (map[string]any, error) {
	home, err := normalizeCodexHome(codexHome)
	if err != nil {
		return nil, err
	}
	if err := ensureCodexHome(home); err != nil {
		return nil, err
	}
	if strings.TrimSpace(backupDir) == "" {
		return nil, errors.New("missing backup path")
	}
	absBackup, err := filepath.Abs(backupDir)
	if err != nil {
		return nil, err
	}
	release, err := acquireLock(home, "restore")
	if err != nil {
		return nil, err
	}
	defer release()

	metadata, err := restoreBackup(absBackup, home)
	if err != nil {
		return nil, err
	}
	return metadata, nil
}

func (s *Service) Prune(codexHome string, keep int) (PruneResult, error) {
	home, err := normalizeCodexHome(codexHome)
	if err != nil {
		return PruneResult{}, err
	}
	if err := ensureCodexHome(home); err != nil {
		return PruneResult{}, err
	}
	if keep < 0 {
		return PruneResult{}, errors.New("keep must be a non-negative integer")
	}
	release, err := acquireLock(home, "prune-backups")
	if err != nil {
		return PruneResult{}, err
	}
	defer release()
	return pruneBackups(home, keep)
}

func (s *Service) ListBackups(codexHome string) ([]backupEntry, error) {
	home, err := normalizeCodexHome(codexHome)
	if err != nil {
		return nil, err
	}
	if err := ensureCodexHome(home); err != nil {
		return nil, err
	}
	return listManagedBackupDirectories(defaultBackupRoot(home))
}

func sidebarSnapshotAddedCount(snapshot *sidebarSyncResult) int {
	if snapshot == nil {
		return 0
	}
	return snapshot.AddedCount
}

func sidebarSnapshotPinnedAddedCount(snapshot *sidebarSyncResult) int {
	if snapshot == nil {
		return 0
	}
	return snapshot.PinnedAddedCount
}

func sidebarSnapshotSkippedPinnedCount(snapshot *sidebarSyncResult) int {
	if snapshot == nil {
		return 0
	}
	return snapshot.SkippedPinnedCount
}

func sidebarSnapshotAddedHintCount(snapshot *sidebarSyncResult) int {
	if snapshot == nil {
		return 0
	}
	return snapshot.AddedThreadWorkspaceHintCount
}

func sidebarSnapshotNormalizedHintCount(snapshot *sidebarSyncResult) int {
	if snapshot == nil {
		return 0
	}
	return snapshot.NormalizedThreadWorkspaceHintCount
}

func SummaryLines(result SyncResult, label string) []string {
	sqliteNote := ""
	if !result.SQLitePresent {
		sqliteNote = " (state_5.sqlite not found)"
	}
	lines := []string{
		fmt.Sprintf("%s provider: %s", label, result.TargetProvider),
		"Codex home: " + result.CodexHome,
		"Backup: " + result.BackupDir,
		fmt.Sprintf("Backup creation time: %d ms", result.BackupDurationMs),
		fmt.Sprintf("Updated rollout files: %d", result.ChangedSessionFiles),
		fmt.Sprintf("Added sidebar projects: %d", result.AddedSidebarProjects),
		fmt.Sprintf("Restored pinned sidebar projects: %d", result.RestoredPinnedSidebarProjects),
		fmt.Sprintf("Skipped missing pinned sidebar projects: %d", result.SkippedMissingPinnedSidebarProjects),
		fmt.Sprintf("Added thread workspace hints: %d", result.AddedThreadWorkspaceHints),
		fmt.Sprintf("Normalized thread workspace hints: %d", result.NormalizedThreadWorkspaceHints),
		fmt.Sprintf("Updated SQLite rows: %d%s", result.SQLiteRowsUpdated, sqliteNote),
		fmt.Sprintf("Relocated SQLite rows: %d%s", result.SQLiteLocationRowsUpdated, sqliteNote),
		fmt.Sprintf("Inserted SQLite rows: %d%s", result.SQLiteRowsInserted, sqliteNote),
		fmt.Sprintf("Normalized SQLite cwd rows: %d%s", result.SQLiteCwdRowsUpdated, sqliteNote),
		fmt.Sprintf("Repaired SQLite user-event rows: %d%s", result.SQLiteUserEventRowsUpdated, sqliteNote),
	}
	if len(result.SkippedLockedRolloutFiles) > 0 {
		preview := result.SkippedLockedRolloutFiles
		extra := 0
		if len(preview) > 5 {
			extra = len(preview) - 5
			preview = preview[:5]
		}
		lines = append(lines, fmt.Sprintf("Skipped locked rollout files: %d", len(result.SkippedLockedRolloutFiles)))
		lines = append(lines, fmt.Sprintf("Locked file(s): %s%s", strings.Join(preview, ", "), map[bool]string{true: fmt.Sprintf(" (+%d more)", extra)}[extra > 0]))
	}
	if result.AutoPruneResult != nil {
		lines = append(lines, fmt.Sprintf(
			"Backup cleanup: deleted %d, remaining %d, freed %s",
			result.AutoPruneResult.DeletedCount,
			result.AutoPruneResult.RemainingCount,
			formatBytes(result.AutoPruneResult.FreedBytes),
		))
	}
	if result.AutoPruneWarning != "" {
		lines = append(lines, "Backup cleanup warning: "+result.AutoPruneWarning)
	}
	return lines
}

func formatBytes(bytes int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	value := float64(bytes)
	unitIndex := 0
	for value >= 1024 && unitIndex < len(units)-1 {
		value /= 1024
		unitIndex++
	}
	if unitIndex == 0 {
		return fmt.Sprintf("%d B", bytes)
	}
	if value >= 10 {
		return fmt.Sprintf("%.1f %s", value, units[unitIndex])
	}
	return fmt.Sprintf("%.2f %s", value, units[unitIndex])
}

func nowMillis() int64 {
	return timeNow().UnixMilli()
}

var timeNow = func() time.Time { return time.Now() }

func dedupeStrings(values []string) []string {
	seen := map[string]bool{}
	var result []string
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	sortStrings(result)
	return result
}

func sortStrings(values []string) {
	sort.Strings(values)
}

func marshalJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func isWindows() bool {
	return runtime.GOOS == "windows"
}
