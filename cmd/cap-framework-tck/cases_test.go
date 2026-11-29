// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cordum-io/cap/v2/internal/tck"
)

const shippedScenarios = "../../spec/tck/scenarios"

func TestCheckWorkerCasesShipped(t *testing.T) {
	if len(workerCases) != 28 {
		t.Fatalf("compiled list has %d ids, want 28", len(workerCases))
	}
	if err := checkWorkerCases(shippedScenarios); err != nil {
		t.Fatal(err)
	}
}

// TestCheckWorkerCasesDrift edits a copy of one suite file, or the compiled list,
// and requires the check to name the drifted id.
func TestCheckWorkerCasesDrift(t *testing.T) {
	const victim = "lifecycle/worker-running-to-failed"
	for _, tc := range []struct {
		name     string
		edit     func(*tck.Suite)
		compiled []string
		want     []string
	}{
		{name: "removed", edit: func(s *tck.Suite) {
			s.Scenarios = slices.DeleteFunc(s.Scenarios, func(sc tck.Scenario) bool { return sc.ID == victim })
		}, want: []string{"missing " + victim}},
		{name: "renamed", edit: func(s *tck.Suite) {
			for i := range s.Scenarios {
				if s.Scenarios[i].ID == victim {
					s.Scenarios[i].ID = victim + "-v2"
				}
			}
		}, want: []string{"missing " + victim, "extra " + victim + "-v2"}},
		{name: "extra", edit: func(s *tck.Suite) {
			s.Scenarios = append(s.Scenarios, tck.Scenario{ID: "lifecycle/worker-new", Role: tck.RoleWorker, Profile: "core", Required: true})
		}, want: []string{"extra lifecycle/worker-new"}},
		{name: "compiled-list-short", compiled: slices.DeleteFunc(slices.Clone(workerCases), func(id string) bool { return id == victim }),
			want: []string{"extra " + victim}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := copySuites(t, tc.edit)
			if tc.compiled != nil {
				saved := workerCases
				workerCases = tc.compiled
				t.Cleanup(func() { workerCases = saved })
			}
			err := checkWorkerCases(dir)
			if err == nil {
				t.Fatal("drift passed the check")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not name %q", err, want)
				}
			}
		})
	}
}

// copySuites copies the shipped worker suites to a temp dir, applying edit (if any)
// to core-lifecycle.json.
func copySuites(t *testing.T, edit func(*tck.Suite)) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range workerSuites {
		data, err := os.ReadFile(filepath.Join(shippedScenarios, name))
		if err != nil {
			t.Fatal(err)
		}
		if edit != nil && name == "core-lifecycle.json" {
			suite, err := tck.LoadSuite(data)
			if err != nil {
				t.Fatal(err)
			}
			edit(suite)
			if data, err = json.Marshal(suite); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
