// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cordum-io/cap/v2/internal/tck"
)

// workerSuites are the suite files that hold worker-role cases
// (docs/adoption/framework-adapters-design.md section 1.1).
var workerSuites = []string{"core-lifecycle.json", "core-cancellation.json", "core-malformed.json", "core-duplicates.json", "core-retries.json"}

// workerCases is the compiled list of the 28 worker-role case ids. A run checks it
// against the shipped suites, so a removed or renamed case fails instead of shrinking the run.
var workerCases = []string{
	"lifecycle/worker-running-to-succeeded",
	"lifecycle/worker-running-to-failed",
	"lifecycle/worker-running-to-failed-retryable",
	"lifecycle/worker-running-to-failed-fatal",
	"lifecycle/worker-same-state-idempotent",
	"lifecycle/worker-rejects-backwards-transition",
	"lifecycle/worker-rejects-second-terminal",
	"cancellation/worker-honors-cancel",
	"malformed/truncated-wire",
	"malformed/overlong-wire",
	"malformed/non-minimal-encoding",
	"malformed/duplicate-oneof",
	"malformed/empty-envelope",
	"malformed/unsupported-protocol-version",
	"malformed/unknown-payload",
	"malformed/oversize-string",
	"malformed/oversize-map",
	"malformed/oversize-repeated",
	"duplicates/worker-exact-redelivery-invokes-handler-once",
	"duplicates/worker-exact-redelivery-replays-idempotent-result",
	"duplicates/worker-distinct-dispatch-is-not-suppressed",
	"retries/worker-new-attempt-invokes-once",
	"retries/worker-rejects-stale-attempt",
	"retries/worker-rejects-future-attempt",
	"retries/worker-rejects-wrong-worker-attempt",
	"retries/worker-honors-active-cancel",
	"retries/worker-rejects-stale-cancel",
	"retries/worker-rejects-wrong-worker-cancel",
}

// checkWorkerCases requires the role=worker ids of the suites in scenarioDir to
// equal workerCases exactly, and names every missing or extra id.
func checkWorkerCases(scenarioDir string) error {
	shipped := map[string]bool{}
	for _, name := range workerSuites {
		data, err := os.ReadFile(filepath.Join(scenarioDir, name))
		if err != nil {
			return err
		}
		suite, err := tck.LoadSuite(data)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, sc := range suite.Scenarios {
			if sc.Role == tck.RoleWorker {
				shipped[sc.ID] = true
			}
		}
	}
	var diffs []string
	for _, id := range workerCases {
		if !shipped[id] {
			diffs = append(diffs, "missing "+id)
		}
		delete(shipped, id)
	}
	for _, id := range slices.Sorted(maps.Keys(shipped)) {
		diffs = append(diffs, "extra "+id)
	}
	if len(diffs) > 0 {
		return fmt.Errorf("worker cases differ from the compiled list: %s", strings.Join(diffs, ", "))
	}
	return nil
}
