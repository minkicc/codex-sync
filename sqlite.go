package codex

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const defaultBusyTimeoutMs = 5000

type sqliteUpdateResult struct {
	UpdatedRows          int
	LocationRowsUpdated  int
	InsertedRows         int
	CwdRowsUpdated       int
	UserEventRowsUpdated int
	DatabasePresent      bool
	ProjectPaths         []string
	ThreadWorkspaceHints []threadWorkspaceHint
}

type threadWorkspaceHint struct {
	ID            string
	WorkspaceRoot string
}

type columnInfo struct {
	Name    string
	Type    string
	NotNull bool
	PK      bool
}

func stateDbPath(codexHome string) string {
	return filepath.Join(codexHome, dbFileBasename)
}

func sqliteStateDbPath(codexHome string) string {
	return filepath.Join(codexHome, "sqlite", dbFileBasename)
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func stateDbPathForRead(codexHome string) string {
	root := stateDbPath(codexHome)
	if pathExists(root) {
		return root
	}
	fallback := sqliteStateDbPath(codexHome)
	if pathExists(fallback) {
		return fallback
	}
	return root
}

func openDatabase(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

func setBusyTimeout(db *sql.DB) {
	_, _ = db.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", defaultBusyTimeoutMs))
}

func isSQLiteBusyError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is locked") ||
		strings.Contains(message, "sqlite_busy") ||
		strings.Contains(message, "busy")
}

func wrapSQLiteBusyError(err error, action string) error {
	if !isSQLiteBusyError(err) {
		return err
	}
	return fmt.Errorf("unable to %s because state_5.sqlite is currently in use; close Codex and the Codex app, then retry: %w", action, err)
}

func readSQLiteProviderCounts(codexHome string) (*ProviderCounts, error) {
	dbPath := stateDbPathForRead(codexHome)
	if !pathExists(dbPath) {
		return nil, nil
	}
	db, err := openDatabase(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT
			CASE
				WHEN model_provider IS NULL OR model_provider = '' THEN '(missing)'
				ELSE model_provider
			END AS model_provider,
			archived,
			COUNT(*) AS count
		FROM threads
		GROUP BY model_provider, archived
		ORDER BY archived, model_provider
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := &ProviderCounts{
		Sessions:         map[string]int{},
		ArchivedSessions: map[string]int{},
	}
	for rows.Next() {
		var provider string
		var archived int
		var count int
		if err := rows.Scan(&provider, &archived, &count); err != nil {
			return nil, err
		}
		if archived != 0 {
			result.ArchivedSessions[provider] = count
		} else {
			result.Sessions[provider] = count
		}
	}
	return result, rows.Err()
}

func assertSQLiteWritable(codexHome string) (sqliteUpdateResult, error) {
	dbPath := stateDbPathForRead(codexHome)
	if !pathExists(dbPath) {
		return sqliteUpdateResult{DatabasePresent: false}, nil
	}
	db, err := openDatabase(dbPath)
	if err != nil {
		return sqliteUpdateResult{}, err
	}
	defer db.Close()
	setBusyTimeout(db)
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		return sqliteUpdateResult{}, wrapSQLiteBusyError(err, "update session provider metadata")
	}
	if _, err := db.Exec("ROLLBACK"); err != nil {
		return sqliteUpdateResult{}, wrapSQLiteBusyError(err, "update session provider metadata")
	}
	return sqliteUpdateResult{DatabasePresent: true}, nil
}

func updateSQLiteProvider(codexHome, target string, afterUpdate func(sqliteUpdateResult) error) (sqliteUpdateResult, error) {
	dbPath := stateDbPathForRead(codexHome)
	if !pathExists(dbPath) {
		result := sqliteUpdateResult{DatabasePresent: false}
		if afterUpdate != nil {
			if err := afterUpdate(result); err != nil {
				return result, err
			}
		}
		return result, nil
	}
	db, err := openDatabase(dbPath)
	if err != nil {
		return sqliteUpdateResult{}, err
	}
	defer db.Close()
	setBusyTimeout(db)

	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		return sqliteUpdateResult{}, wrapSQLiteBusyError(err, "update session provider metadata")
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = db.Exec("ROLLBACK")
		}
	}()

	res, err := db.Exec(`UPDATE threads SET model_provider = ? WHERE COALESCE(model_provider, '') <> ?`, target, target)
	if err != nil {
		return sqliteUpdateResult{}, wrapSQLiteBusyError(err, "update session provider metadata")
	}
	updatedRows, _ := res.RowsAffected()

	locationRows, err := reconcileSQLiteThreadLocations(db, codexHome, target)
	if err != nil {
		return sqliteUpdateResult{}, err
	}
	insertedRows, err := insertMissingSQLiteThreads(db, codexHome, target)
	if err != nil {
		return sqliteUpdateResult{}, err
	}
	cwdRows, err := normalizeSQLiteCwdPaths(db)
	if err != nil {
		return sqliteUpdateResult{}, err
	}
	userEventRows, err := repairSQLiteHasUserEventRows(db)
	if err != nil {
		return sqliteUpdateResult{}, err
	}
	projectPaths, err := collectSQLiteProjectPaths(db)
	if err != nil {
		return sqliteUpdateResult{}, err
	}
	hints, err := collectSQLiteThreadWorkspaceHints(db)
	if err != nil {
		return sqliteUpdateResult{}, err
	}

	result := sqliteUpdateResult{
		UpdatedRows:          int(updatedRows),
		LocationRowsUpdated:  locationRows,
		InsertedRows:         insertedRows,
		CwdRowsUpdated:       cwdRows,
		UserEventRowsUpdated: userEventRows,
		DatabasePresent:      true,
		ProjectPaths:         projectPaths,
		ThreadWorkspaceHints: hints,
	}
	if afterUpdate != nil {
		if err := afterUpdate(result); err != nil {
			return result, err
		}
	}

	if _, err := db.Exec("COMMIT"); err != nil {
		return sqliteUpdateResult{}, wrapSQLiteBusyError(err, "update session provider metadata")
	}
	committed = true

	return result, nil
}

func tableColumns(db *sql.DB, table string) ([]columnInfo, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var columns []columnInfo
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, pk int
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return nil, err
		}
		columns = append(columns, columnInfo{
			Name:    name,
			Type:    columnType,
			NotNull: notNull != 0,
			PK:      pk != 0,
		})
	}
	return columns, rows.Err()
}

func hasColumn(db *sql.DB, table, name string) bool {
	columns, err := tableColumns(db, table)
	if err != nil {
		return false
	}
	for _, column := range columns {
		if column.Name == name {
			return true
		}
	}
	return false
}

func collectSQLiteProjectPaths(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`
		SELECT DISTINCT cwd
		FROM threads
		WHERE TRIM(COALESCE(cwd, '')) <> ''
		ORDER BY LOWER(cwd), cwd
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var cwd string
		if err := rows.Scan(&cwd); err != nil {
			return nil, err
		}
		paths = append(paths, cwd)
	}
	return paths, rows.Err()
}

func collectSQLiteThreadWorkspaceHints(db *sql.DB) ([]threadWorkspaceHint, error) {
	if !hasColumn(db, "threads", "has_user_event") || !hasColumn(db, "threads", "cwd") {
		return []threadWorkspaceHint{}, nil
	}
	rows, err := db.Query(`
		SELECT id, cwd
		FROM threads
		WHERE archived = 0
		  AND has_user_event = 1
		  AND TRIM(COALESCE(id, '')) <> ''
		  AND TRIM(COALESCE(cwd, '')) <> ''
		ORDER BY id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hints []threadWorkspaceHint
	for rows.Next() {
		var hint threadWorkspaceHint
		if err := rows.Scan(&hint.ID, &hint.WorkspaceRoot); err != nil {
			return nil, err
		}
		hints = append(hints, hint)
	}
	return hints, rows.Err()
}

func reconcileSQLiteThreadLocations(db *sql.DB, codexHome, target string) (int, error) {
	hasRolloutPath := hasColumn(db, "threads", "rollout_path")
	hasArchived := hasColumn(db, "threads", "archived")
	hasArchivedAt := hasColumn(db, "threads", "archived_at")
	if !hasRolloutPath && !hasArchived {
		return 0, nil
	}

	type existingThread struct {
		ID          string
		RolloutPath sql.NullString
		Archived    sql.NullInt64
	}
	rows, err := db.Query("SELECT id, rollout_path, archived FROM threads")
	if err != nil {
		return 0, err
	}
	existingByID := map[string]existingThread{}
	for rows.Next() {
		var thread existingThread
		if err := rows.Scan(&thread.ID, &thread.RolloutPath, &thread.Archived); err != nil {
			rows.Close()
			return 0, err
		}
		existingByID[thread.ID] = thread
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	updated := 0
	for _, dirName := range sessionDirs {
		archived := dirName == "archived_sessions"
		files, _ := listRolloutFiles(filepath.Join(codexHome, dirName))
		for _, filePath := range files {
			entry := readRolloutThreadEntry(filePath, archived, target)
			if entry == nil {
				continue
			}
			existing, ok := existingByID[entry.ID]
			if !ok {
				continue
			}
			var updates []string
			var args []any
			if hasRolloutPath && filepath.Clean(existing.RolloutPath.String) != filepath.Clean(filePath) {
				updates = append(updates, "rollout_path = ?")
				args = append(args, filePath)
			}
			if hasArchived && existing.Archived.Int64 != entry.Archived {
				updates = append(updates, "archived = ?")
				args = append(args, entry.Archived)
			}
			if hasArchivedAt && existing.Archived.Int64 != entry.Archived {
				updates = append(updates, "archived_at = ?")
				if entry.ArchivedAt != nil {
					args = append(args, *entry.ArchivedAt)
				} else {
					args = append(args, nil)
				}
			}
			if len(updates) == 0 {
				continue
			}
			args = append(args, entry.ID)
			query := "UPDATE threads SET " + strings.Join(updates, ", ") + " WHERE id = ?"
			res, err := db.Exec(query, args...)
			if err != nil {
				return 0, err
			}
			if affected, _ := res.RowsAffected(); affected > 0 {
				updated++
			}
		}
	}
	return updated, nil
}

func insertMissingSQLiteThreads(db *sql.DB, codexHome, target string) (int, error) {
	columns, err := tableColumns(db, "threads")
	if err != nil {
		return 0, nil
	}
	columnNames := map[string]bool{}
	for _, column := range columns {
		columnNames[column.Name] = true
	}
	if !columnNames["id"] || !columnNames["rollout_path"] {
		return 0, nil
	}

	existingRows, err := db.Query("SELECT id, rollout_path FROM threads")
	if err != nil {
		return 0, err
	}
	existingIDs := map[string]bool{}
	existingPaths := map[string]bool{}
	for existingRows.Next() {
		var id string
		var rolloutPath sql.NullString
		if err := existingRows.Scan(&id, &rolloutPath); err != nil {
			existingRows.Close()
			return 0, err
		}
		if id != "" {
			existingIDs[id] = true
		}
		if rolloutPath.Valid && rolloutPath.String != "" {
			existingPaths[strings.ToLower(filepath.Clean(rolloutPath.String))] = true
		}
	}
	existingRows.Close()
	if err := existingRows.Err(); err != nil {
		return 0, err
	}

	columnList := make([]string, 0, len(columns))
	for _, column := range columns {
		columnList = append(columnList, column.Name)
	}
	placeholders := strings.TrimRight(strings.Repeat("?, ", len(columnList)), ", ")
	query := fmt.Sprintf("INSERT OR IGNORE INTO threads (%s) VALUES (%s)", strings.Join(columnList, ", "), placeholders)

	inserted := 0
	for _, dirName := range sessionDirs {
		archived := dirName == "archived_sessions"
		files, _ := listRolloutFiles(filepath.Join(codexHome, dirName))
		for _, filePath := range files {
			normalizedPath := strings.ToLower(filepath.Clean(filePath))
			if existingPaths[normalizedPath] {
				continue
			}
			entry := readRolloutThreadEntry(filePath, archived, target)
			if entry == nil || existingIDs[entry.ID] {
				continue
			}
			values := entry.values()
			var args []any
			for _, column := range columns {
				value, ok := values[column.Name]
				if ok && value != nil {
					args = append(args, value)
					continue
				}
				args = append(args, columnFallback(column))
			}
			res, err := db.Exec(query, args...)
			if err != nil {
				return 0, err
			}
			if affected, _ := res.RowsAffected(); affected > 0 {
				inserted++
			}
			existingIDs[entry.ID] = true
			existingPaths[normalizedPath] = true
		}
	}
	return inserted, nil
}

func columnFallback(column columnInfo) any {
	if column.NotNull && !column.PK {
		if strings.Contains(strings.ToUpper(column.Type), "INT") {
			return 0
		}
		return ""
	}
	return nil
}

func normalizeSQLiteCwdPaths(db *sql.DB) (int, error) {
	if !isWindows() || !hasColumn(db, "threads", "cwd") {
		return 0, nil
	}
	rows, err := db.Query(`SELECT id, cwd FROM threads WHERE cwd LIKE '\\?\%'`)
	if err != nil {
		return 0, err
	}
	type cwdRow struct {
		ID  string
		Cwd string
	}
	var rowsToUpdate []cwdRow
	for rows.Next() {
		var row cwdRow
		if err := rows.Scan(&row.ID, &row.Cwd); err != nil {
			rows.Close()
			return 0, err
		}
		rowsToUpdate = append(rowsToUpdate, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	updated := 0
	for _, row := range rowsToUpdate {
		normalized := normalizeSQLiteCwd(row.Cwd)
		if normalized == "" || normalized == row.Cwd {
			continue
		}
		res, err := db.Exec("UPDATE threads SET cwd = ? WHERE id = ?", normalized, row.ID)
		if err != nil {
			return 0, err
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			updated++
		}
	}
	return updated, nil
}

func normalizeSQLiteCwd(cwd string) string {
	if !isWindows() || !strings.HasPrefix(strings.ToLower(cwd), `\\?\`) {
		return ""
	}
	normalized, ok := normalizeWorkspaceRootPath(cwd)
	if !ok || normalized == cwd {
		return ""
	}
	return normalized
}

func repairSQLiteHasUserEventRows(db *sql.DB) (int, error) {
	if !hasColumn(db, "threads", "has_user_event") || !hasColumn(db, "threads", "rollout_path") {
		return 0, nil
	}
	rows, err := db.Query(`
		SELECT id, rollout_path
		FROM threads
		WHERE has_user_event = 0
		  AND TRIM(COALESCE(rollout_path, '')) <> ''
	`)
	if err != nil {
		return 0, err
	}
	type eventRow struct {
		ID          string
		RolloutPath string
	}
	var rowsToUpdate []eventRow
	for rows.Next() {
		var row eventRow
		if err := rows.Scan(&row.ID, &row.RolloutPath); err != nil {
			rows.Close()
			return 0, err
		}
		rowsToUpdate = append(rowsToUpdate, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	updated := 0
	for _, row := range rowsToUpdate {
		hasEvent, err := rolloutHasUserEvent(row.RolloutPath)
		if err != nil || !hasEvent {
			continue
		}
		res, err := db.Exec("UPDATE threads SET has_user_event = 1 WHERE id = ?", row.ID)
		if err != nil {
			return 0, err
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			updated++
		}
	}
	return updated, nil
}

func rolloutHasUserEvent(rolloutPath string) (bool, error) {
	data, err := os.ReadFile(rolloutPath)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			continue
		}
		if record["type"] == "event_msg" {
			if payload, ok := record["payload"].(map[string]any); ok && payload["type"] == "user_message" {
				return true, nil
			}
		}
	}
	return false, nil
}
