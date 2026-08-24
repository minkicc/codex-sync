package main

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/minkicc/codex-sync"
)

type cliOptions struct {
	codexHome     string
	provider      string
	keep          *int
	restorePinned bool
	positionals   []string
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		return
	}

	command := os.Args[1]
	opts := parseOptions(os.Args[2:])

	var err error
	switch command {
	case "status":
		err = runStatus(opts)
	case "sync":
		err = runSync(opts)
	case "switch":
		err = runSwitch(opts)
	case "prune":
		err = runPrune(opts)
	case "restore":
		err = runRestore(opts)
	case "backups":
		err = runBackups(opts)
	case "help", "--help", "-h":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", command)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`codex-sync

Usage:
  codex-sync status [--codex-home PATH]
  codex-sync sync [--provider ID] [--keep N] [--restore-pinned-projects] [--codex-home PATH]
  codex-sync switch <provider-id> [--keep N] [--restore-pinned-projects] [--codex-home PATH]
  codex-sync prune [--keep N] [--codex-home PATH]
  codex-sync restore <backup-dir> [--codex-home PATH]
  codex-sync backups [--codex-home PATH]
`)
}

func parseOptions(args []string) cliOptions {
	var opts cliOptions
	for i := 0; i < len(args); i++ {
		arg := args[i]
		value := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}

		switch {
		case arg == "--codex-home":
			opts.codexHome = value()
		case strings.HasPrefix(arg, "--codex-home="):
			opts.codexHome = strings.TrimPrefix(arg, "--codex-home=")
		case arg == "--provider":
			opts.provider = value()
		case strings.HasPrefix(arg, "--provider="):
			opts.provider = strings.TrimPrefix(arg, "--provider=")
		case arg == "--keep":
			raw := value()
			if n, err := strconv.Atoi(raw); err == nil {
				opts.keep = &n
			}
		case strings.HasPrefix(arg, "--keep="):
			if n, err := strconv.Atoi(strings.TrimPrefix(arg, "--keep=")); err == nil {
				opts.keep = &n
			}
		case arg == "--restore-pinned-projects":
			opts.restorePinned = true
		default:
			opts.positionals = append(opts.positionals, arg)
		}
	}
	return opts
}

func runStatus(opts cliOptions) error {
	service := &codex.Service{}
	status, err := service.Status(opts.codexHome)
	if err != nil {
		return err
	}

	implicit := ""
	if status.CurrentProviderImplicit {
		implicit = " (implicit default)"
	}
	fmt.Printf("Codex home: %s\n", status.CodexHome)
	fmt.Printf("Current provider: %s%s\n", status.CurrentProvider, implicit)
	fmt.Printf("Configured providers: %s\n", strings.Join(status.ConfiguredProviders, ", "))
	fmt.Printf("Backups: %d (%s)\n", status.BackupSummary.Count, formatBytes(status.BackupSummary.TotalBytes))
	fmt.Printf("Backup root: %s\n", status.BackupRoot)
	fmt.Println()
	fmt.Println("Rollout files:")
	fmt.Printf("  sessions: %s\n", formatCounts(status.RolloutCounts.Sessions))
	fmt.Printf("  archived_sessions: %s\n", formatCounts(status.RolloutCounts.ArchivedSessions))
	fmt.Println()
	fmt.Println("SQLite state:")
	if status.SQLiteCounts == nil {
		fmt.Println("  state_5.sqlite not found")
	} else {
		fmt.Printf("  sessions: %s\n", formatCounts(status.SQLiteCounts.Sessions))
		fmt.Printf("  archived_sessions: %s\n", formatCounts(status.SQLiteCounts.ArchivedSessions))
	}
	return nil
}

func runSync(opts cliOptions) error {
	service := &codex.Service{}
	result, err := service.SyncWithProgress(codex.SyncRequest{
		Provider:              opts.provider,
		KeepCount:             opts.keep,
		RestorePinnedProjects: opts.restorePinned,
		CodexHome:             opts.codexHome,
	}, func(line string) {
		fmt.Println(line)
	})
	if err != nil {
		return err
	}
	for _, line := range codex.SummaryLines(result, "Synchronized") {
		fmt.Println(line)
	}
	return nil
}

func runSwitch(opts cliOptions) error {
	provider := strings.TrimSpace(opts.provider)
	if provider == "" && len(opts.positionals) > 0 {
		provider = opts.positionals[0]
	}
	service := &codex.Service{}
	result, err := service.SwitchWithProgress(provider, opts.codexHome, keepOrDefault(opts.keep), opts.restorePinned, func(line string) {
		fmt.Println(line)
	})
	if err != nil {
		return err
	}
	for _, line := range codex.SummaryLines(result, "Switched to") {
		fmt.Println(line)
	}
	return nil
}

func runPrune(opts cliOptions) error {
	service := &codex.Service{}
	result, err := service.Prune(opts.codexHome, keepOrDefault(opts.keep))
	if err != nil {
		return err
	}
	fmt.Printf("Backup root: %s\n", result.BackupRoot)
	fmt.Printf("Deleted backups: %d\n", result.DeletedCount)
	fmt.Printf("Remaining backups: %d\n", result.RemainingCount)
	fmt.Printf("Freed space: %s\n", formatBytes(result.FreedBytes))
	return nil
}

func runRestore(opts cliOptions) error {
	backupDir := ""
	if len(opts.positionals) > 0 {
		backupDir = opts.positionals[0]
	}
	service := &codex.Service{}
	metadata, err := service.Restore(backupDir, opts.codexHome)
	if err != nil {
		return err
	}
	fmt.Printf("Restored backup: %s\n", backupDir)
	fmt.Printf("Codex home: %v\n", metadata["codexHome"])
	fmt.Printf("Provider at backup time: %v\n", metadata["targetProvider"])
	return nil
}

func runBackups(opts cliOptions) error {
	service := &codex.Service{}
	backups, err := service.ListBackups(opts.codexHome)
	if err != nil {
		return err
	}
	if len(backups) == 0 {
		fmt.Println("(none)")
		return nil
	}
	for _, backup := range backups {
		fmt.Printf("%s\t%s\n", backup.Name, formatBytes(backup.Size))
	}
	return nil
}

func keepOrDefault(value *int) int {
	if value == nil {
		return 5
	}
	return *value
}

func formatCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return "(none)"
	}
	providers := make([]string, 0, len(counts))
	for provider := range counts {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	parts := make([]string, 0, len(providers))
	for _, provider := range providers {
		parts = append(parts, fmt.Sprintf("%s: %d", provider, counts[provider]))
	}
	return strings.Join(parts, ", ")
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
