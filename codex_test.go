package codex

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestConfigParsingAndRewrite(t *testing.T) {
	text := "# comment\nmodel_provider = \"openai\"\n\n[model_providers.heyroute]\nbase_url = \"https://example.com\"\n"
	current := currentProviderFromConfig(text)
	if current.Provider != "openai" || current.Implicit {
		t.Fatalf("unexpected current provider: %+v", current)
	}
	if got := setRootProviderInConfigText(text, "heyroute"); !strings.Contains(got, `model_provider = "heyroute"`) {
		t.Fatalf("provider not rewritten: %s", got)
	}

	implicit := currentProviderFromConfig("base_url = \"x\"\n")
	if implicit.Provider != defaultProvider || !implicit.Implicit {
		t.Fatalf("expected implicit default provider, got %+v", implicit)
	}
}

func TestNormalizeWorkspaceRootPath(t *testing.T) {
	normalized, ok := normalizeWorkspaceRootPath(`\\?\C:\Users\demo\project\`)
	if !ok || strings.ToLower(normalized) != `c:\users\demo\project` {
		t.Fatalf("unexpected windows normalization: %q %v", normalized, ok)
	}
}

func TestScanAndRewriteSessions(t *testing.T) {
	home := t.TempDir()
	sessions := filepath.Join(home, "sessions")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessions, "rollout-123.jsonl")
	first := `{"type":"session_meta","payload":{"id":"thread-1","model_provider":"openai","title":"hi"}}` + "\n" + `{"type":"event_msg","payload":{"type":"user_message","message":"hello"}}` + "\n"
	if err := os.WriteFile(path, []byte(first), 0o644); err != nil {
		t.Fatal(err)
	}

	changes, counts, err := scanSessions(home, "heyroute", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 {
		t.Fatalf("expected 1 change, got %d", len(changes))
	}
	if counts.Sessions["openai"] != 1 {
		t.Fatalf("unexpected counts: %+v", counts)
	}

	applied, skipped := applySessionChanges(changes)
	if len(applied) != 1 || len(skipped) != 0 {
		t.Fatalf("unexpected apply result: applied=%d skipped=%v", len(applied), skipped)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"model_provider":"heyroute"`) {
		t.Fatalf("rollout first line was not rewritten: %s", string(data))
	}
	if !strings.Contains(string(data), `"message":"hello"`) {
		t.Fatalf("rollout tail was not preserved: %s", string(data))
	}
}

func TestUpdateSQLiteProvider(t *testing.T) {
	home := t.TempDir()
	dbPath := filepath.Join(home, "state_5.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE threads (
		id TEXT PRIMARY KEY,
		rollout_path TEXT,
		model_provider TEXT,
		archived INTEGER DEFAULT 0,
		archived_at INTEGER,
		cwd TEXT,
		has_user_event INTEGER DEFAULT 0,
		title TEXT
	)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO threads (id, rollout_path, model_provider, archived, cwd, has_user_event) VALUES
		('t1', 'C:\proj\rollout-t1.jsonl', 'openai', 0, 'C:\proj', 1),
		('t2', 'C:\proj\rollout-t2.jsonl', 'openai', 1, 'C:\proj', 1)`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	result, err := updateSQLiteProvider(home, "heyroute", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.UpdatedRows != 2 {
		t.Fatalf("expected 2 updated rows, got %+v", result)
	}

	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var provider string
	if err := db.QueryRow("SELECT model_provider FROM threads WHERE id = 't1'").Scan(&provider); err != nil {
		t.Fatal(err)
	}
	if provider != "heyroute" {
		t.Fatalf("provider not updated: %q", provider)
	}
}

func TestServiceSyncEndToEnd(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	configText := "model_provider = \"openai\"\n\n[model_providers.openai]\nbase_url = \"https://openai\"\n\n[model_providers.heyroute]\nbase_url = \"https://heyroute\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0o644); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(home, "sessions", "rollout-1.jsonl")
	if err := os.WriteFile(rollout, []byte(`{"type":"session_meta","payload":{"id":"t1","model_provider":"openai","title":"hello"}}`+"\n"+`{"type":"event_msg","payload":{"type":"user_message","message":"hi"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(home, "state_5.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE threads (
		id TEXT PRIMARY KEY,
		rollout_path TEXT,
		model_provider TEXT,
		archived INTEGER DEFAULT 0,
		archived_at INTEGER,
		cwd TEXT,
		has_user_event INTEGER DEFAULT 0,
		title TEXT
	)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO threads (id, rollout_path, model_provider, archived, cwd, has_user_event) VALUES ('t1', ?, 'openai', 0, 'C:\proj', 1)`, rollout)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	if err := os.WriteFile(filepath.Join(home, globalStateFileBasename), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	keep := 5
	result, err := (&Service{}).Sync(SyncRequest{Provider: "heyroute", KeepCount: &keep, CodexHome: home})
	if err != nil {
		t.Fatal(err)
	}
	if result.TargetProvider != "heyroute" || result.ChangedSessionFiles != 1 || result.SQLiteRowsUpdated != 1 {
		t.Fatalf("unexpected sync result: %+v", result)
	}

	data, err := os.ReadFile(rollout)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"model_provider":"heyroute"`) {
		t.Fatalf("rollout was not updated: %s", string(data))
	}

	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var provider string
	if err := db.QueryRow("SELECT model_provider FROM threads WHERE id = 't1'").Scan(&provider); err != nil {
		t.Fatal(err)
	}
	if provider != "heyroute" {
		t.Fatalf("sqlite provider not updated: %q", provider)
	}

	status, err := (&Service{}).Status(home)
	if err != nil {
		t.Fatal(err)
	}
	if status.BackupSummary.Count < 1 {
		t.Fatalf("expected at least one backup, got %+v", status.BackupSummary)
	}
}

func TestSyncProgressStages(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = \"openai\"\n\n[model_providers.openai]\nbase_url = \"https://openai\"\n\n[model_providers.heyroute]\nbase_url = \"https://heyroute\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sessions", "rollout-1.jsonl"), []byte(`{"type":"session_meta","payload":{"id":"t1","model_provider":"openai"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var lines []string
	keep := 5
	if _, err := (&Service{}).SyncWithProgress(SyncRequest{Provider: "heyroute", KeepCount: &keep, CodexHome: home}, func(line string) {
		lines = append(lines, line)
	}); err != nil {
		t.Fatal(err)
	}

	joined := strings.Join(lines, "\n")
	expected := []string{
		"[1/7] Scanning rollout files...",
		"[2/7] Checking locked rollout files...",
		"[3/7] Creating backup...",
		"[4/7] Updating SQLite...",
		"[5/7] Rewriting rollout files...",
		"[6/7] Syncing sidebar projects...",
		"[7/7] Cleaning backups...",
	}
	lastIndex := -1
	for _, stage := range expected {
		index := strings.Index(joined, stage)
		if index < 0 {
			t.Fatalf("missing progress stage %q in output:\n%s", stage, joined)
		}
		if index <= lastIndex {
			t.Fatalf("progress stages out of order near %q:\n%s", stage, joined)
		}
		lastIndex = index
	}
}
