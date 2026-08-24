package codex

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	providerLineRe    = regexp.MustCompile(`^model_provider\s*=\s*"([^"]+)"\s*$`)
	providerSectionRe = regexp.MustCompile(`^\[model_providers\.([A-Za-z0-9_.-]+)]\s*$`)
)

type configInfo struct {
	Provider string
	Implicit bool
}

func configPath(codexHome string) string {
	return filepath.Join(codexHome, "config.toml")
}

func readConfigText(codexHome string) (string, error) {
	data, err := os.ReadFile(configPath(codexHome))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func writeConfigText(path, text string) error {
	return os.WriteFile(path, []byte(text), 0o644)
}

func currentProviderFromConfig(text string) configInfo {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			break
		}
		if match := providerLineRe.FindStringSubmatch(trimmed); match != nil {
			return configInfo{Provider: match[1], Implicit: false}
		}
	}
	return configInfo{Provider: defaultProvider, Implicit: true}
}

func listConfiguredProviderIds(text string) []string {
	seen := map[string]bool{defaultProvider: true}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if match := providerSectionRe.FindStringSubmatch(trimmed); match != nil {
			seen[match[1]] = true
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func configDeclaresProvider(text, provider string) bool {
	for _, id := range listConfiguredProviderIds(text) {
		if id == provider {
			return true
		}
	}
	return false
}

func setRootProviderInConfigText(text, provider string) string {
	lines := strings.Split(text, "\n")
	insertIndex := len(lines)
	trailingNewline := strings.HasSuffix(text, "\n")

	for index := 0; index < len(lines); index++ {
		line := lines[index]
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			insertIndex = index + 1
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			insertIndex = index
			break
		}
		if strings.HasPrefix(trimmed, "model_provider") && strings.Contains(trimmed, "=") {
			lines[index] = `model_provider = "` + escapeTomlString(provider) + `"`
			return joinLines(lines, trailingNewline)
		}
		insertIndex = index + 1
	}

	line := `model_provider = "` + escapeTomlString(provider) + `"`
	lines = append(lines[:insertIndex], append([]string{line}, lines[insertIndex:]...)...)
	return joinLines(lines, trailingNewline)
}

func escapeTomlString(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return value
}

func joinLines(lines []string, trailingNewline bool) string {
	text := strings.Join(lines, "\n")
	if trailingNewline {
		return text + "\n"
	}
	return text
}
