// Package checkrun executes check plans (exclusive and shared phases,
// fail-fast, per-step timeouts, logs), computes reuse input keys
// (go-module-closure, input-files), enforces commit hygiene and writes
// receipts and check.finished events.
package checkrun
