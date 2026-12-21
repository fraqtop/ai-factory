---
name: use-modern-go
description: Use before writing, modifying, reviewing, fixing, or refactoring Go code, including starting a brand-new Go project in an empty directory with no go.mod. Provides JetBrains' version-aware modern Go guidelines so the model uses language and standard-library features newer than its training cutoff.
metadata:
  source: https://github.com/JetBrains/go-modern-guidelines
  version: v0.1.1
---

# Modern Go Guidelines CLI

Always write modern, idiomatic Go code. Use the Modern Go Guidelines CLI as the source of truth for modern Go idioms that may be newer than your knowledge cutoff.

Command:

- Linux or macOS: `sh "<skill-dir>/scripts/run-tool.sh"`
- Windows PowerShell: `& '<skill-dir>\scripts\run-tool.ps1'`

First run and approvals:

On first use, the wrapper installs the Modern Go Guidelines CLI in a local cache directory. The binary stays cached, so later runs work without downloading it again.

Subcommands:

- `list`
- `explain`

## New project, or a directory without go.mod

This skill is global and does not depend on project files. The CLI resolves the target Go version from `go.mod`, `go.work`, an explicit `--go-version`, and finally the installed Go toolchain. An empty directory with no `go.mod` therefore still resolves to the installed toolchain version (for example Go 1.27), not to the model's training cutoff.

For a new Go project:

1. Determine the target version with `go env GOVERSION`, for example `go1.27.3`.
2. Run `go mod init <module-path>` so `go.mod` records that version, then run `list --file-path .` from the project root (or pass `--go-version "$(go env GOVERSION)"`). Do this before writing code.
3. Always pass an explicit `--file-path` (a `.go` file, `go.mod`, or the project directory). Do not rely on a bare `list` to discover `go.mod` from the current directory in the released CLI.
4. Do not silently downgrade to an older Go style because the directory was empty or because existing examples use old idioms.

## Unfamiliar features

If a returned guideline names a function, syntax, or package you have not seen before (likely anything added after your training cutoff), call `explain <guideline-id>` and read its examples before using it. Never invent an API or syntax: verify it with the skill, `go doc`, or a compile check.

## Before editing Go code

1. Call the wrapper's `list` subcommand for the relevant Go file.

   Prefer passing the file you are about to edit:

   ```sh
   sh "<skill-dir>/scripts/run-tool.sh" list --file-path path/to/file.go
   ```

   On Windows, use the PowerShell wrapper with the same arguments.

   The CLI resolves the applicable Go version from go.mod, go.work, the local Go toolchain, or an explicit override.

2. If the target Go version is already known, you may pass it directly:

   ```sh
   sh "<skill-dir>/scripts/run-tool.sh" list --go-version 1.24
   ```

3. Read the complete list output before deciding which guidelines apply.

   The list output is ordered newest first. Read the full output because older supported guidelines may still apply.

   Do not pipe the output through head, tail, grep, sed, or any other truncating/filtering command. Important guidelines may otherwise be missed.

4. Treat returned guidelines as authoritative for modern Go style choices in code you are editing.

   If a guideline applies, follow it even when nearby code or repository convention uses an older pattern. Skip it only when it would not compile, would change behavior, or clearly does not match the edited code. Before skipping a returned guideline that seems relevant, call the wrapper's `explain` subcommand for that guideline ID.

Call `explain` only when a specific guideline may apply and you need the detailed explanation or examples. Request only the guideline IDs you intend to evaluate or apply:

```sh
sh "<skill-dir>/scripts/run-tool.sh" explain sync_waitgroup_go
```

Multiple guideline IDs may be requested as positional arguments:

```sh
sh "<skill-dir>/scripts/run-tool.sh" explain atomic_types errors_as_type
```

Do not call `explain` without guideline IDs. Use `list` first to discover the short guideline list for the target Go version, then call `explain` for the specific returned IDs that need more context.
