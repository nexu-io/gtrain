// Package assembly implements board, drop, bisect, restack and the replay
// engine (the _replay-<train> worktree), plus the dependency rules they
// share (named deps, positional deps narrowed by a trial merge).
//
// The commands in internal/cli wire an Env from their Ctx; this package
// never imports cli. `replay --rules` is pure over events and lives in
// internal/rules (replay.go); the STALE marking rule is in
// internal/rules/rules_assembly.go.
package assembly
