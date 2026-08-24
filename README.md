# codex-sync

A Go reimplementation of the Codex thread synchronization tool, with the same
progress output and behavior as `codex-threadkeeper`, but with no Node.js
runtime dependency.

It keeps Codex threads visible by syncing session metadata, SQLite state, and
managed backups.

## Install

```bash
go install github.com/minkicc/codex-sync/cmd/codex-sync@latest
```

## Usage

```text
codex-sync status
codex-sync sync [--provider ID] [--keep N] [--restore-pinned-projects] [--codex-home PATH]
codex-sync switch <provider-id> [--keep N] [--restore-pinned-projects] [--codex-home PATH]
codex-sync prune [--keep N] [--codex-home PATH]
codex-sync restore <backup-dir> [--codex-home PATH]
codex-sync backups [--codex-home PATH]
```

## License

[MIT](LICENSE)