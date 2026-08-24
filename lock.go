package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	lockCreateRetryCount = 3
	lockCreateRetryDelay = 75 * time.Millisecond
)

type lockOwner struct {
	PID       int    `json:"pid"`
	StartedAt string `json:"started_at"`
	Label     string `json:"label"`
	Cwd       string `json:"cwd"`
}

func acquireLock(codexHome, label string) (func(), error) {
	lockDir := filepath.Join(codexHome, "tmp", lockName)
	if err := os.MkdirAll(filepath.Dir(lockDir), 0o755); err != nil {
		return nil, err
	}

	var lastErr error
	for attempt := 0; attempt <= lockCreateRetryCount; attempt++ {
		err := os.Mkdir(lockDir, 0o755)
		if err == nil {
			owner := lockOwner{
				PID:       os.Getpid(),
				StartedAt: time.Now().UTC().Format(time.RFC3339),
				Label:     label,
				Cwd:       currentWorkingDirectory(),
			}
			data, _ := json.MarshalIndent(owner, "", "  ")
			if writeErr := os.WriteFile(filepath.Join(lockDir, "owner.json"), data, 0o644); writeErr != nil {
				_ = os.RemoveAll(lockDir)
				return nil, writeErr
			}
			var released bool
			return func() {
				if released {
					return
				}
				released = true
				_ = os.RemoveAll(lockDir)
			}, nil
		}
		if os.IsExist(err) {
			return nil, fmt.Errorf("lock already exists at %s; close Codex/App and retry, or remove the stale lock", lockDir)
		}
		lastErr = err
		if attempt >= lockCreateRetryCount {
			break
		}
		time.Sleep(lockCreateRetryDelay)
	}
	return nil, lastErr
}

func currentWorkingDirectory() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return dir
}
