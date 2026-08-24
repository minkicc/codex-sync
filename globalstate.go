package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

type sidebarSyncResult struct {
	FilePath                           string
	Existed                            bool
	OriginalText                       string
	Modified                           bool
	AddedProjects                      []string
	AddedCount                         int
	PinnedAddedProjects                []string
	PinnedAddedCount                   int
	SkippedPinnedProjects              []string
	SkippedPinnedCount                 int
	AddedThreadWorkspaceHints          []threadWorkspaceHint
	AddedThreadWorkspaceHintCount      int
	NormalizedThreadWorkspaceHints     []threadWorkspaceHint
	NormalizedThreadWorkspaceHintCount int
}

type globalStateFile struct {
	Exists   bool
	FilePath string
	Text     string
	Data     map[string]any
}

type pinnedProjectsFile struct {
	Exists   bool
	FilePath string
	Projects []string
}

func globalStatePath(codexHome string) string {
	return filepath.Join(codexHome, globalStateFileBasename)
}

func normalizeWorkspaceRootPath(root string) (string, bool) {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return "", false
	}
	if strings.HasPrefix(trimmed, `\\?\`) {
		trimmed = trimmed[4:]
	}

	if runtime.GOOS == "windows" {
		trimmed = strings.ReplaceAll(trimmed, "/", `\`)
		normalized := filepath.Clean(trimmed)
		if len(normalized) >= 2 && normalized[1] == ':' && normalized[0] >= 'a' && normalized[0] <= 'z' {
			normalized = strings.ToUpper(normalized[:1]) + normalized[1:]
		}
		if normalized != `\` && normalized != `/` && len(normalized) > 3 {
			normalized = strings.TrimRight(normalized, `\/`)
		}
		return normalized, true
	}

	normalized := filepath.Clean(trimmed)
	if normalized == "." || normalized == "" {
		return "", false
	}
	return normalized, true
}

func workspaceRootKey(root string) string {
	normalized, ok := normalizeWorkspaceRootPath(root)
	if !ok {
		return ""
	}
	return strings.ToLower(normalized)
}

func isCodexWorktreePath(key, codexHomeKey string) bool {
	if key == "" {
		return false
	}
	if codexHomeKey != "" && strings.HasPrefix(key, codexHomeKey+`\worktrees\`) {
		return true
	}
	return strings.Contains(key, `\.codex\worktrees\`)
}

func collectSidebarProjectCandidates(roots []string, codexHome string) []string {
	codexHomeKey := workspaceRootKey(codexHome)
	unique := map[string]string{}
	for _, root := range roots {
		normalized, ok := normalizeWorkspaceRootPath(root)
		if !ok {
			continue
		}
		key := workspaceRootKey(normalized)
		if key == "" || key == codexHomeKey {
			continue
		}
		if isCodexWorktreePath(key, codexHomeKey) {
			continue
		}
		if _, exists := unique[key]; !exists {
			unique[key] = normalized
		}
	}
	result := make([]string, 0, len(unique))
	for _, value := range unique {
		result = append(result, value)
	}
	sort.Slice(result, func(i, j int) bool {
		left := workspaceRootKey(result[i])
		right := workspaceRootKey(result[j])
		if left != right {
			return left < right
		}
		return result[i] < result[j]
	})
	return result
}

func readGlobalState(codexHome string) (globalStateFile, error) {
	filePath := globalStatePath(codexHome)
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return globalStateFile{Exists: false, FilePath: filePath}, nil
		}
		return globalStateFile{}, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return globalStateFile{}, err
	}
	if parsed == nil {
		return globalStateFile{}, &json.UnmarshalTypeError{Value: "null"}
	}
	return globalStateFile{
		Exists:   true,
		FilePath: filePath,
		Text:     string(data),
		Data:     parsed,
	}, nil
}

func syncSidebarProjects(codexHome string, workspaceRoots []string, threadHints []threadWorkspaceHint, pinned []string) (*sidebarSyncResult, error) {
	state, err := readGlobalState(codexHome)
	if err != nil {
		return nil, err
	}

	known := collectSidebarProjectCandidates(appendStrings(
		stringArray(state.Data, "electron-saved-workspace-roots"),
		stringArray(state.Data, "project-order"),
		stringArray(state.Data, "active-workspace-roots"),
	), codexHome)
	sqliteKeys := map[string]bool{}
	for _, root := range collectSidebarProjectCandidates(workspaceRoots, codexHome) {
		sqliteKeys[workspaceRootKey(root)] = true
	}
	normalizedCandidates := make([]string, 0)
	for _, root := range known {
		if sqliteKeys[workspaceRootKey(root)] {
			normalizedCandidates = append(normalizedCandidates, root)
		}
	}
	normalizedPinned := collectSidebarProjectCandidates(pinned, codexHome)

	workspaceRootsList := stringArray(state.Data, "electron-saved-workspace-roots")
	projectOrderList := stringArray(state.Data, "project-order")
	workspaceRootKeys := stringKeySet(workspaceRootsList)
	projectOrderKeys := stringKeySet(projectOrderList)

	addedProjects := make([]string, 0)
	for _, root := range normalizedCandidates {
		key := workspaceRootKey(root)
		if key == "" || (workspaceRootKeys[key] && projectOrderKeys[key]) {
			continue
		}
		addedProjects = append(addedProjects, root)
		if !workspaceRootKeys[key] {
			workspaceRootsList = append(workspaceRootsList, root)
			workspaceRootKeys[key] = true
		}
		if !projectOrderKeys[key] {
			projectOrderList = append(projectOrderList, root)
			projectOrderKeys[key] = true
		}
	}

	skippedPinned := make([]string, 0)
	pinnedAdded := make([]string, 0)
	for _, root := range normalizedPinned {
		if _, err := os.Stat(root); err != nil {
			if os.IsNotExist(err) {
				skippedPinned = append(skippedPinned, root)
				continue
			}
			return nil, err
		}
		key := workspaceRootKey(root)
		if key == "" || (workspaceRootKeys[key] && projectOrderKeys[key]) {
			continue
		}
		if !workspaceRootKeys[key] {
			workspaceRootsList = append(workspaceRootsList, root)
			workspaceRootKeys[key] = true
		}
		if !projectOrderKeys[key] {
			projectOrderList = append(projectOrderList, root)
			projectOrderKeys[key] = true
		}
		pinnedAdded = append(pinnedAdded, root)
	}

	allowedKeys := map[string]bool{}
	for key := range workspaceRootKeys {
		allowedKeys[key] = true
	}
	for key := range projectOrderKeys {
		allowedKeys[key] = true
	}

	currentHints := map[string]any{}
	if value, ok := state.Data["thread-workspace-root-hints"].(map[string]any); ok {
		currentHints = value
	}
	nextHints := map[string]any{}
	for key, value := range currentHints {
		nextHints[key] = value
	}
	addedHints := make([]threadWorkspaceHint, 0)
	normalizedHints := make([]threadWorkspaceHint, 0)
	for _, hint := range threadHints {
		if hint.ID == "" {
			continue
		}
		normalized, ok := normalizeWorkspaceRootPath(hint.WorkspaceRoot)
		if !ok {
			continue
		}
		key := workspaceRootKey(normalized)
		if key == "" || !allowedKeys[key] {
			continue
		}
		existing, hasExisting := currentHints[hint.ID]
		if hasExisting && existing == normalized {
			continue
		}
		nextHints[hint.ID] = normalized
		if hasExisting {
			normalizedHints = append(normalizedHints, threadWorkspaceHint{ID: hint.ID, WorkspaceRoot: normalized})
		} else {
			addedHints = append(addedHints, threadWorkspaceHint{ID: hint.ID, WorkspaceRoot: normalized})
		}
	}

	if len(addedProjects) == 0 && len(pinnedAdded) == 0 && len(addedHints) == 0 && len(normalizedHints) == 0 {
		return &sidebarSyncResult{
			FilePath:              state.FilePath,
			Existed:               state.Exists,
			OriginalText:          state.Text,
			Modified:              false,
			AddedProjects:         []string{},
			PinnedAddedProjects:   []string{},
			SkippedPinnedProjects: skippedPinned,
			SkippedPinnedCount:    len(skippedPinned),
		}, nil
	}

	nextState := map[string]any{}
	if state.Exists {
		for key, value := range state.Data {
			nextState[key] = value
		}
	}
	nextState["electron-saved-workspace-roots"] = workspaceRootsList
	nextState["project-order"] = projectOrderList
	nextState["thread-workspace-root-hints"] = nextHints

	data, err := json.Marshal(nextState)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(state.FilePath, data, 0o644); err != nil {
		return nil, err
	}

	return &sidebarSyncResult{
		FilePath:                           state.FilePath,
		Existed:                            state.Exists,
		OriginalText:                       state.Text,
		Modified:                           true,
		AddedProjects:                      addedProjects,
		AddedCount:                         len(addedProjects),
		PinnedAddedProjects:                pinnedAdded,
		PinnedAddedCount:                   len(pinnedAdded),
		SkippedPinnedProjects:              skippedPinned,
		SkippedPinnedCount:                 len(skippedPinned),
		AddedThreadWorkspaceHints:          addedHints,
		AddedThreadWorkspaceHintCount:      len(addedHints),
		NormalizedThreadWorkspaceHints:     normalizedHints,
		NormalizedThreadWorkspaceHintCount: len(normalizedHints),
	}, nil
}

func restoreGlobalStateSnapshot(snapshot *sidebarSyncResult) error {
	if snapshot == nil || snapshot.FilePath == "" {
		return nil
	}
	if snapshot.Existed {
		return os.WriteFile(snapshot.FilePath, []byte(snapshot.OriginalText), 0o644)
	}
	return os.Remove(snapshot.FilePath)
}

func stringArray(data map[string]any, key string) []string {
	if data == nil {
		return []string{}
	}
	raw, ok := data[key].([]any)
	if !ok {
		return []string{}
	}
	result := make([]string, 0, len(raw))
	for _, value := range raw {
		if text, ok := value.(string); ok {
			result = append(result, text)
		}
	}
	return result
}

func stringKeySet(values []string) map[string]bool {
	result := map[string]bool{}
	for _, value := range values {
		if key := workspaceRootKey(value); key != "" {
			result[key] = true
		}
	}
	return result
}

func appendStrings(values []string, extra ...[]string) []string {
	result := append([]string{}, values...)
	for _, group := range extra {
		result = append(result, group...)
	}
	return result
}

func readPinnedProjects(codexHome string) (pinnedProjectsFile, error) {
	filePath := pinnedSidebarProjectsPath(codexHome)
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return pinnedProjectsFile{Exists: false, FilePath: filePath, Projects: []string{}}, nil
		}
		return pinnedProjectsFile{}, err
	}
	var parsed struct {
		Version  int      `json:"version"`
		Projects []string `json:"projects"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return pinnedProjectsFile{}, err
	}
	if parsed.Version != 1 {
		return pinnedProjectsFile{}, &json.UnmarshalTypeError{Value: "version"}
	}
	var projects []string
	for _, project := range parsed.Projects {
		if normalized, ok := normalizeWorkspaceRootPath(project); ok {
			projects = append(projects, normalized)
		}
	}
	return pinnedProjectsFile{Exists: true, FilePath: filePath, Projects: dedupeProjects(projects)}, nil
}

func dedupeProjects(projects []string) []string {
	unique := map[string]string{}
	var order []string
	for _, project := range projects {
		normalized, ok := normalizeWorkspaceRootPath(project)
		if !ok {
			continue
		}
		key := workspaceRootKey(normalized)
		if key == "" {
			continue
		}
		if _, exists := unique[key]; !exists {
			unique[key] = normalized
			order = append(order, normalized)
		}
	}
	return order
}
