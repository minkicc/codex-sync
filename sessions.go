package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var modelProviderValueRe = regexp.MustCompile(`("model_provider"\s*:\s*)"[^"]*"`)

type sessionChange struct {
	Path              string
	ThreadID          string
	Directory         string
	OriginalFirstLine string
	OriginalSeparator string
	OriginalOffset    int64
	OriginalSize      int64
	OriginalMtimeMs   int64
	UpdatedFirstLine  string
}

type firstLineRecord struct {
	firstLine string
	separator string
	offset    int64
}

func listRolloutFiles(rootDir string) ([]string, error) {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		fullPath := filepath.Join(rootDir, entry.Name())
		if entry.IsDir() {
			children, err := listRolloutFiles(fullPath)
			if err == nil {
				files = append(files, children...)
			}
			continue
		}
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "rollout-") && strings.HasSuffix(entry.Name(), ".jsonl") {
			files = append(files, fullPath)
		}
	}
	return files, nil
}

func readFirstLineRecord(filePath string) (firstLineRecord, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return firstLineRecord{}, err
	}
	newlineIndex := bytes.IndexByte(data, '\n')
	if newlineIndex == -1 {
		return firstLineRecord{
			firstLine: string(data),
			separator: "",
			offset:    int64(len(data)),
		}, nil
	}
	crlf := newlineIndex > 0 && data[newlineIndex-1] == '\r'
	lineEnd := newlineIndex
	separator := "\n"
	if crlf {
		lineEnd = newlineIndex - 1
		separator = "\r\n"
	}
	return firstLineRecord{
		firstLine: string(data[:lineEnd]),
		separator: separator,
		offset:    int64(newlineIndex + 1),
	}, nil
}

func parseSessionMetaRecord(firstLine string) (map[string]any, bool) {
	if strings.TrimSpace(firstLine) == "" {
		return nil, false
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(firstLine), &record); err != nil {
		return nil, false
	}
	if record["type"] != "session_meta" {
		return nil, false
	}
	payload, ok := record["payload"].(map[string]any)
	if !ok || payload == nil {
		return nil, false
	}
	return record, true
}

func metaProvider(record map[string]any) string {
	payload, _ := record["payload"].(map[string]any)
	value, _ := payload["model_provider"].(string)
	return value
}

func rewriteModelProvider(firstLine, provider string) string {
	if modelProviderValueRe.MatchString(firstLine) {
		return modelProviderValueRe.ReplaceAllString(firstLine, `${1}`+strconv.Quote(provider))
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(firstLine), &record); err != nil {
		return firstLine
	}
	if payload, ok := record["payload"].(map[string]any); ok {
		payload["model_provider"] = provider
		if data, err := json.Marshal(record); err == nil {
			return string(data)
		}
	}
	return firstLine
}

func scanSessions(codexHome, targetProvider string, statusOnly bool) ([]sessionChange, ProviderCounts, error) {
	counts := ProviderCounts{
		Sessions:         map[string]int{},
		ArchivedSessions: map[string]int{},
	}
	var changes []sessionChange

	for _, dirName := range sessionDirs {
		rootDir := filepath.Join(codexHome, dirName)
		rolloutPaths, err := listRolloutFiles(rootDir)
		if err != nil {
			continue
		}
		bucket := counts.Sessions
		if dirName == "archived_sessions" {
			bucket = counts.ArchivedSessions
		}

		for _, rolloutPath := range rolloutPaths {
			record, err := readFirstLineRecord(rolloutPath)
			if err != nil {
				continue
			}
			meta, ok := parseSessionMetaRecord(record.firstLine)
			if !ok {
				continue
			}
			currentProvider := metaProvider(meta)
			if currentProvider == "" {
				currentProvider = "(missing)"
			}
			bucket[currentProvider]++

			if !statusOnly && targetProvider != "" && currentProvider != targetProvider {
				info, statErr := os.Stat(rolloutPath)
				if statErr != nil {
					continue
				}
				threadID, _ := meta["payload"].(map[string]any)["id"].(string)
				changes = append(changes, sessionChange{
					Path:              rolloutPath,
					ThreadID:          threadID,
					Directory:         dirName,
					OriginalFirstLine: record.firstLine,
					OriginalSeparator: record.separator,
					OriginalOffset:    record.offset,
					OriginalSize:      info.Size(),
					OriginalMtimeMs:   info.ModTime().UnixMilli(),
					UpdatedFirstLine:  rewriteModelProvider(record.firstLine, targetProvider),
				})
			}
		}
	}

	return changes, counts, nil
}

func splitLockedSessionChanges(changes []sessionChange) ([]sessionChange, []string) {
	// Keep the implementation portable: locked files are discovered during
	// apply/rename and reported as skipped. This avoids platform-specific
	// sharing-mode checks while still protecting concurrent Codex edits.
	return changes, nil
}

func applySessionChanges(changes []sessionChange) ([]sessionChange, []string) {
	var applied []sessionChange
	var skipped []string
	for _, change := range changes {
		ok, err := tryRewriteCollectedFirstLine(change)
		if err != nil || !ok {
			skipped = append(skipped, change.Path)
			continue
		}
		applied = append(applied, change)
	}
	return applied, skipped
}

func tryRewriteCollectedFirstLine(change sessionChange) (bool, error) {
	current, err := readFirstLineRecord(change.Path)
	if err != nil {
		return false, nil
	}
	if current.firstLine != change.OriginalFirstLine || current.offset != change.OriginalOffset {
		return false, nil
	}
	info, err := os.Stat(change.Path)
	if err != nil {
		return false, nil
	}
	if info.Size() != change.OriginalSize {
		return false, nil
	}

	headerOnly := change.OriginalOffset >= change.OriginalSize
	if err := rewriteFirstLineAt(change.Path, change.UpdatedFirstLine, change.OriginalSeparator, headerOnly); err != nil {
		return false, nil
	}
	return true, nil
}

func restoreSessionChanges(changes []sessionChange) error {
	for _, change := range changes {
		headerOnly := change.OriginalOffset >= change.OriginalSize
		if err := rewriteFirstLineAt(change.Path, change.OriginalFirstLine, change.OriginalSeparator, headerOnly); err != nil {
			return err
		}
	}
	return nil
}

func rewriteFirstLineAt(filePath, firstLine, separator string, headerOnly bool) error {
	var buffer bytes.Buffer
	buffer.WriteString(firstLine)
	if separator != "" {
		buffer.WriteString(separator)
	}
	if !headerOnly {
		record, err := readFirstLineRecord(filePath)
		if err != nil {
			return err
		}
		tail, err := readFileTail(filePath, record.offset)
		if err != nil {
			return err
		}
		buffer.Write(tail)
	}

	tmpPath := fmt.Sprintf("%s.threadkeeper.%d.%d.tmp", filePath, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, buffer.Bytes(), 0o644); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func readFileTail(filePath string, offset int64) ([]byte, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

type rolloutThreadEntry struct {
	ID               string
	RolloutPath      string
	CreatedAt        int64
	UpdatedAt        int64
	Source           string
	ModelProvider    string
	Cwd              string
	Title            string
	SandboxPolicy    string
	ApprovalMode     string
	TokensUsed       int64
	HasUserEvent     int64
	Archived         int64
	ArchivedAt       *int64
	GitSHA           *string
	GitBranch        *string
	GitOriginURL     *string
	CLIVersion       string
	FirstUserMessage string
	AgentNickname    *string
	AgentRole        *string
	MemoryMode       string
	Model            *string
	ReasoningEffort  *string
	AgentPath        *string
	CreatedAtMs      int64
	UpdatedAtMs      int64
	ThreadSource     *string
	Preview          string
	RecencyAt        int64
	RecencyAtMs      int64
}

func (e rolloutThreadEntry) values() map[string]any {
	values := map[string]any{
		"id":                 e.ID,
		"rollout_path":       e.RolloutPath,
		"created_at":         e.CreatedAt,
		"updated_at":         e.UpdatedAt,
		"source":             e.Source,
		"model_provider":     e.ModelProvider,
		"cwd":                e.Cwd,
		"title":              e.Title,
		"sandbox_policy":     e.SandboxPolicy,
		"approval_mode":      e.ApprovalMode,
		"tokens_used":        e.TokensUsed,
		"has_user_event":     e.HasUserEvent,
		"archived":           e.Archived,
		"cli_version":        e.CLIVersion,
		"first_user_message": e.FirstUserMessage,
		"memory_mode":        e.MemoryMode,
		"created_at_ms":      e.CreatedAtMs,
		"updated_at_ms":      e.UpdatedAtMs,
		"preview":            e.Preview,
		"recency_at":         e.RecencyAt,
		"recency_at_ms":      e.RecencyAtMs,
	}
	setPtr(values, "archived_at", e.ArchivedAt)
	setPtr(values, "git_sha", e.GitSHA)
	setPtr(values, "git_branch", e.GitBranch)
	setPtr(values, "git_origin_url", e.GitOriginURL)
	setPtr(values, "agent_nickname", e.AgentNickname)
	setPtr(values, "agent_role", e.AgentRole)
	setPtr(values, "model", e.Model)
	setPtr(values, "reasoning_effort", e.ReasoningEffort)
	setPtr(values, "agent_path", e.AgentPath)
	setPtr(values, "thread_source", e.ThreadSource)
	return values
}

func setPtr(values map[string]any, key string, ptr any) {
	if ptr == nil {
		return
	}
	switch v := ptr.(type) {
	case *int64:
		if v != nil {
			values[key] = *v
		}
	case *string:
		if v != nil {
			values[key] = *v
		}
	}
}

func readRolloutThreadEntry(filePath string, archived bool, targetProvider string) *rolloutThreadEntry {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil
	}

	var meta map[string]any
	var turnContext map[string]any
	firstUserMessage := ""
	hasUserEvent := false
	var lastTimestampMs int64 = -1

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			continue
		}
		if ts := parseTimestampMs(stringValue(record["timestamp"])); ts != nil && *ts > lastTimestampMs {
			lastTimestampMs = *ts
		}
		if record["type"] == "session_meta" {
			if payload, ok := record["payload"].(map[string]any); ok {
				meta = payload
			}
			continue
		}
		if record["type"] == "turn_context" {
			if payload, ok := record["payload"].(map[string]any); ok {
				turnContext = payload
			}
			continue
		}
		if message := userMessageText(record); message != "" {
			hasUserEvent = true
			if firstUserMessage == "" {
				firstUserMessage = message
			}
		}
	}

	id := stringValue(metaValue(meta, "id"))
	if id == "" {
		return nil
	}

	createdAtMs := orTimestamp(parseTimestampMs(stringValue(metaValue(meta, "timestamp"))), lastTimestampMs, 0)
	updatedAtMs := maxTimestamp(lastTimestampMs, createdAtMs)
	cwd := normalizeWorkspaceRootForThread(stringValue(turnContextValue(turnContext, "cwd")))
	if cwd == "" {
		cwd = normalizeWorkspaceRootForThread(stringValue(metaValue(meta, "cwd")))
	}
	title := stringValue(metaValue(meta, "title"))
	if title == "" {
		title = firstUserMessage
	}

	reasoning := firstNonEmptyString(
		turnContextValue(turnContext, "reasoning_effort"),
		turnContextValue(turnContext, "effort"),
	)
	if reasoning == "" {
		if collab, ok := turnContextValue(turnContext, "collaboration_mode").(map[string]any); ok {
			if settings, ok := collab["settings"].(map[string]any); ok {
				reasoning = stringValue(settings["reasoning_effort"])
			}
		}
	}

	entry := &rolloutThreadEntry{
		ID:               id,
		RolloutPath:      filePath,
		CreatedAt:        secondsFromMs(createdAtMs),
		UpdatedAt:        secondsFromMs(updatedAtMs),
		Source:           orString(metaValue(meta, "source"), "cli"),
		ModelProvider:    targetProvider,
		Cwd:              cwd,
		Title:            title,
		SandboxPolicy:    stringifySandboxPolicy(turnContextValue(turnContext, "sandbox_policy"), metaValue(meta, "sandbox_policy")),
		ApprovalMode:     orString(turnContextValue(turnContext, "approval_policy"), stringValue(metaValue(meta, "approval_policy")), ""),
		TokensUsed:       0,
		HasUserEvent:     boolToInt64(hasUserEvent),
		Archived:         boolToInt64(archived),
		CLIVersion:       stringValue(metaValue(meta, "cli_version")),
		FirstUserMessage: firstUserMessage,
		MemoryMode:       orString(turnContextValue(turnContext, "memory_mode"), "enabled"),
		CreatedAtMs:      createdAtMs,
		UpdatedAtMs:      updatedAtMs,
		Preview:          firstUserMessage,
		RecencyAt:        secondsFromMs(updatedAtMs),
		RecencyAtMs:      updatedAtMs,
	}
	if archived {
		val := secondsFromMs(updatedAtMs)
		entry.ArchivedAt = &val
	}
	entry.GitSHA = optionalString(turnContextValue(turnContext, "git_sha"), metaValue(meta, "git_sha"))
	entry.GitBranch = optionalString(turnContextValue(turnContext, "git_branch"), metaValue(meta, "git_branch"))
	entry.GitOriginURL = optionalString(turnContextValue(turnContext, "git_origin_url"), metaValue(meta, "git_origin_url"))
	entry.AgentNickname = optionalString(turnContextValue(turnContext, "agent_nickname"), metaValue(meta, "agent_nickname"))
	entry.AgentRole = optionalString(turnContextValue(turnContext, "agent_role"), metaValue(meta, "agent_role"))
	entry.Model = optionalString(turnContextValue(turnContext, "model"), metaValue(meta, "model"))
	entry.AgentPath = optionalString(turnContextValue(turnContext, "agent_path"), metaValue(meta, "agent_path"))
	entry.ThreadSource = optionalString(metaValue(meta, "thread_source"), nil)
	if reasoning != "" {
		entry.ReasoningEffort = &reasoning
	}
	return entry
}

func metaValue(meta map[string]any, key string) any {
	if meta == nil {
		return nil
	}
	return meta[key]
}

func turnContextValue(turnContext map[string]any, key string) any {
	if turnContext == nil {
		return nil
	}
	return turnContext[key]
}

func stringValue(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func orString(values ...any) string {
	for _, value := range values {
		if text := stringValue(value); text != "" {
			return text
		}
	}
	return ""
}

func firstNonEmptyString(values ...any) string {
	return orString(values...)
}

func optionalString(values ...any) *string {
	text := orString(values...)
	if text == "" {
		return nil
	}
	return &text
}

func boolToInt64(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

func secondsFromMs(ms int64) int64 {
	if ms < 0 {
		return 0
	}
	return ms / 1000
}

func orTimestamp(value *int64, fallbacks ...int64) int64 {
	if value != nil && *value >= 0 {
		return *value
	}
	for _, fallback := range fallbacks {
		if fallback >= 0 {
			return fallback
		}
	}
	return 0
}

func maxTimestamp(left, right int64) int64 {
	if left > right {
		return left
	}
	return right
}

func parseTimestampMs(value string) *int64 {
	if value == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			ms := parsed.UnixMilli()
			return &ms
		}
	}
	if unix, err := strconv.ParseInt(value, 10, 64); err == nil {
		if unix < 1e12 {
			unix *= 1000
		}
		return &unix
	}
	return nil
}

func userMessageText(record map[string]any) string {
	if record["type"] == "event_msg" {
		if payload, ok := record["payload"].(map[string]any); ok && payload["type"] == "user_message" {
			return stringValue(payload["message"])
		}
	}
	if record["type"] == "response_item" {
		if payload, ok := record["payload"].(map[string]any); ok && payload["type"] == "message" && payload["role"] == "user" {
			return textFromContent(payload["content"])
		}
	}
	return ""
}

func textFromContent(content any) string {
	switch value := content.(type) {
	case string:
		return value
	case []any:
		var parts []string
		for _, part := range value {
			switch p := part.(type) {
			case string:
				parts = append(parts, p)
			case map[string]any:
				if text := stringValue(p["text"]); text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func stringifySandboxPolicy(values ...any) string {
	for _, value := range values {
		if value == nil {
			continue
		}
		if text, ok := value.(string); ok {
			return text
		}
		if data, err := json.Marshal(value); err == nil {
			return string(data)
		}
	}
	return ""
}

func normalizeWorkspaceRootForThread(cwd string) string {
	normalized, ok := normalizeWorkspaceRootPath(cwd)
	if !ok {
		return ""
	}
	return normalized
}
