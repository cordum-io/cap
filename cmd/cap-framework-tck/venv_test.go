//go:build frameworktck

// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFrameworkVenvs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 28*time.Minute)
	defer cancel()
	python, err := findPython(ctx, os.Getenv("CAP_FRAMEWORK_TCK_PYTHON"))
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	scheduler, err := buildScheduler(ctx, root, out)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(scheduler); err != nil || info.Size() == 0 {
		t.Fatalf("scheduler build: %v", err)
	}
	for _, framework := range []string{"langgraph", "crewai"} {
		t.Run(framework, func(t *testing.T) {
			lock := filepath.Join(root, "adapters", framework, "requirements.lock")
			installed, err := buildFramework(ctx, root, python, framework, lock, out)
			if err != nil {
				t.Fatal(err)
			}
			assertInstalled(t, ctx, installed, framework)
			if framework == "langgraph" {
				t.Run("missing-dependency", func(t *testing.T) { missingDependency(t, ctx, root, python, lock, out) })
				t.Run("outside-venv", func(t *testing.T) { outsideVenv(t, ctx, python, installed) })
			}
		})
	}
}

func assertInstalled(t *testing.T, ctx context.Context, python, framework string) {
	t.Helper()
	// This independent positive control checks both installed artifacts rather than
	// relying only on buildFramework's successful return or its own path checker.
	const probe = `import importlib.metadata as m, pathlib, sys
p = pathlib.Path(sys.prefix).resolve()
for name in sys.argv[1:]:
 d = pathlib.Path(m.distribution(name).locate_file("")).resolve()
 assert d.is_relative_to(p), (name, d, p)
 print(name, d)`
	output, err := runBuild(ctx, errToolchain, filepath.Dir(python), python, "-I", "-c", probe, "cap-sdk-python", "cap-adapter-"+framework)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("INSTALLED %s\n%s", framework, output)
	if err := inspectVenv(ctx, python, framework); err != nil {
		t.Fatal(err)
	}
	t.Logf("NO_CORDUM %s PASS", framework)
}

func missingDependency(t *testing.T, ctx context.Context, root, python, lock, out string) {
	t.Helper()
	original, err := os.ReadFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	entry := regexp.MustCompile(`(?m)^redis==[^\n]*(?:\n[ \t]+[^\n]*)*\n?`)
	if len(entry.FindAll(original, -1)) != 1 {
		t.Fatal("expected one redis lock entry")
	}
	reduced := filepath.Join(t.TempDir(), "requirements.lock")
	if err := os.WriteFile(reduced, entry.ReplaceAll(original, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = buildFramework(ctx, root, python, "langgraph", reduced, out)
	if !errors.Is(err, errMissingDependency) || !strings.Contains(err.Error(), "pip check") || !strings.Contains(err.Error(), "redis") {
		t.Fatalf("expected pip check's missing redis error, got %v", err)
	}
	t.Log("MISSING_DEPENDENCY pip check redis PASS")
}

func outsideVenv(t *testing.T, ctx context.Context, python, installed string) {
	t.Helper()
	venv := filepath.Join(t.TempDir(), "venv")
	if _, err := runBuild(ctx, errToolchain, filepath.Dir(venv), python, "-I", "-m", "venv", venv); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(venv, "bin", "python")
	if runtime.GOOS == "windows" {
		fresh = filepath.Join(venv, "Scripts", "python.exe")
	}
	const site = `import sysconfig; print(sysconfig.get_paths()["purelib"])`
	source, err := runBuild(ctx, errToolchain, filepath.Dir(installed), installed, "-I", "-c", site)
	if err != nil {
		t.Fatal(err)
	}
	target, err := runBuild(ctx, errToolchain, venv, fresh, "-I", "-c", site)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(strings.TrimSpace(string(target)), "outside.pth")
	if err := os.WriteFile(path, []byte(strings.TrimSpace(string(source))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := inspectVenv(ctx, fresh, "langgraph"); !errors.Is(err, errNotInVenv) {
		t.Fatalf("outside distribution = %v", err)
	}
	t.Log("OUTSIDE_VENV rejected PASS")
}
