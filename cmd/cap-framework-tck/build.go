// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var (
	errMissingInterpreter = errors.New("missing Python 3.11-3.13 interpreter")
	errMissingWheel       = errors.New("missing wheel")
	errMissingDependency  = errors.New("missing dependency")
	errNotInVenv          = errors.New("distribution outside venv")
	errCordumDependency   = errors.New("Cordum dependency")
	errToolchain          = errors.New("toolchain failure")
)

var distributionSeparators = regexp.MustCompile(`[-_.]+`)

func normalizedName(name string) string {
	return distributionSeparators.ReplaceAllString(strings.ToLower(name), "-")
}

func noCordum(modules, distributions []string) error {
	for _, module := range modules {
		for _, forbidden := range []string{"github.com/cordum/cordum", "github.com/cordum-io/cordum", "github.com/cordum-io/cordum-packs"} {
			if module == forbidden || strings.HasPrefix(module, forbidden+"/") {
				return fmt.Errorf("%w: %s", errCordumDependency, module)
			}
		}
	}
	for _, name := range distributions {
		if strings.HasPrefix(normalizedName(name), "cordum") {
			return fmt.Errorf("%w: %s", errCordumDependency, name)
		}
	}
	return nil
}

func runBuild(ctx context.Context, kind error, dir, executable string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir, cmd.WaitDelay = dir, 5*time.Second
	var buffer bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buffer, &buffer
	err := runBuildCommand(ctx, cmd)
	output := buffer.Bytes()
	if err != nil {
		tail := output
		if len(tail) > 4000 {
			tail = tail[len(tail)-4000:]
		}
		return nil, fmt.Errorf("%w: %s %v: %w\n%s", kind, executable, args, errors.Join(err, ctx.Err()), tail)
	}
	return output, nil
}

// waitBuildTree waits for a started cmd and keeps its Cancel, which ends the
// whole process tree, armed until Wait returns. exec stops watching ctx once
// the direct child is reaped, while a descendant may still hold the pipes.
func waitBuildTree(ctx context.Context, cmd *exec.Cmd) error {
	cancelled := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { cancelled <- cmd.Cancel() })
	err := cmd.Wait()
	if stop() {
		return err
	}
	// Joining the cancel goroutine also keeps it from outliving platform cleanup.
	if cancelErr := <-cancelled; cancelErr != nil && !errors.Is(cancelErr, os.ErrProcessDone) {
		err = errors.Join(err, fmt.Errorf("cancel build process tree: %w", cancelErr))
	}
	if err == nil {
		err = ctx.Err()
	}
	return err
}

func checkGoDependencies(ctx context.Context, root string) error {
	output, err := runBuild(ctx, errToolchain, root, "go", "list", "-deps", "-f", "{{if .Module}}{{.Module.Path}}{{end}}", "./cmd/cap-reference-scheduler", "./cmd/cap-framework-tck")
	if err != nil {
		return err
	}
	return noCordum(strings.Fields(string(output)), nil)
}

func buildScheduler(ctx context.Context, root, out string) (string, error) {
	name := "cap-reference-scheduler"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path, err := filepath.Abs(filepath.Join(out, name))
	if err != nil {
		return "", fmt.Errorf("%w: %w", errToolchain, err)
	}
	_, err = runBuild(ctx, errToolchain, root, "go", "build", "-o", path, "./cmd/cap-reference-scheduler")
	return path, err
}

func findPython(ctx context.Context, requested string) (string, error) {
	candidates := []string{requested}
	if requested == "" {
		candidates = []string{"python3", "python"}
	}
	var failures error
	for _, candidate := range candidates {
		path, err := exec.LookPath(candidate)
		if err == nil {
			_, err = runBuild(ctx, errMissingInterpreter, "", path, "-I", "-c", "import sys; print(sys.version); sys.exit(not ((3,11) <= sys.version_info[:2] <= (3,13)))")
			if err == nil {
				return path, nil
			}
		}
		failures = errors.Join(failures, err)
	}
	return "", fmt.Errorf("%w: %w", errMissingInterpreter, failures)
}

// buildFramework leaves successful artifacts in out, whose lifetime the caller owns.
// Failed runs remove their venv, copied sources and wheels before returning.
func buildFramework(ctx context.Context, root, python, framework, lock, out string) (_ string, err error) {
	if framework != "langgraph" && framework != "crewai" {
		return "", fmt.Errorf("%w: unknown framework %q", errToolchain, framework)
	}
	python, err = findPython(ctx, python)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(out, framework+"-")
	if err != nil {
		return "", fmt.Errorf("%w: %w", errToolchain, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}()
	venv := filepath.Join(dir, "venv")
	if _, err = runBuild(ctx, errToolchain, dir, python, "-I", "-m", "venv", venv); err != nil {
		return "", err
	}
	python = filepath.Join(venv, "bin", "python")
	if runtime.GOOS == "windows" {
		python = filepath.Join(venv, "Scripts", "python.exe")
	}
	if _, err = runBuild(ctx, errMissingDependency, dir, python, "-I", "-m", "pip", "install", "--disable-pip-version-check", "--require-hashes", "--no-deps", "-r", lock); err != nil {
		return "", err
	}
	wheels := filepath.Join(dir, "wheels")
	if err = buildWheels(ctx, python, root, framework, dir, wheels); err != nil {
		return "", err
	}
	if err = installWheels(ctx, python, framework, wheels); err != nil {
		return "", err
	}
	if err = inspectVenv(ctx, python, framework); err != nil {
		return "", err
	}
	return python, nil
}

func buildWheels(ctx context.Context, python, root, framework, dir, wheels string) error {
	for i, source := range []string{filepath.Join(root, "sdk", "python"), filepath.Join(root, "adapters", framework)} {
		copyDir := filepath.Join(dir, fmt.Sprintf("source-%d", i))
		if _, err := runBuild(ctx, errToolchain, dir, python, "-I", "-c", "import shutil,sys; shutil.copytree(sys.argv[1],sys.argv[2],ignore=shutil.ignore_patterns('build','dist','__pycache__','*.egg-info'))", source, copyDir); err != nil {
			return err
		}
		if _, err := runBuild(ctx, errToolchain, dir, python, "-I", "-m", "build", "--no-isolation", "--wheel", "--outdir", wheels, copyDir); err != nil {
			return err
		}
	}
	return nil
}

func installWheels(ctx context.Context, python, framework, dir string) error {
	for _, name := range []string{"cap_sdk_python", "cap_adapter_" + framework} {
		wheels, err := filepath.Glob(filepath.Join(dir, name+"-*.whl"))
		if err != nil || len(wheels) != 1 {
			return fmt.Errorf("%w: %s: found %d wheels (%v)", errMissingWheel, name, len(wheels), err)
		}
	}
	if _, err := runBuild(ctx, errToolchain, dir, python, "-I", "-m", "pip", "install", "--disable-pip-version-check", "--no-index", "--no-deps", "--find-links", dir, "cap-sdk-python", "cap-adapter-"+framework); err != nil {
		return err
	}
	_, err := runBuild(ctx, errMissingDependency, dir, python, "-I", "-m", "pip", "check")
	return err
}

func inspectVenv(ctx context.Context, python, framework string) error {
	const probe = `import importlib.metadata as m, json, pathlib, sys
print(json.dumps({"prefix": str(pathlib.Path(sys.prefix).resolve()), "distributions": [
{"name": d.metadata["Name"], "location": str(pathlib.Path(d.locate_file("")).resolve())} for d in m.distributions()]}))`
	output, err := runBuild(ctx, errToolchain, filepath.Dir(python), python, "-I", "-c", probe)
	if err != nil {
		return err
	}
	var info struct {
		Prefix        string
		Distributions []struct{ Name, Location string }
	}
	if err := json.Unmarshal(output, &info); err != nil {
		return fmt.Errorf("%w: probe JSON: %w", errToolchain, err)
	}
	expected, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(python)))
	if err != nil {
		return fmt.Errorf("%w: %w", errNotInVenv, err)
	}
	if !strings.EqualFold(filepath.Clean(expected), filepath.Clean(info.Prefix)) {
		return fmt.Errorf("%w: sys.prefix %s != %s", errNotInVenv, info.Prefix, expected)
	}
	names, found := []string{}, map[string]bool{}
	for _, d := range info.Distributions {
		names = append(names, d.Name)
		name := normalizedName(d.Name)
		if name != "cap-sdk-python" && name != "cap-adapter-"+framework {
			continue
		}
		rel, err := filepath.Rel(expected, d.Location)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("%w: %s at %s", errNotInVenv, d.Name, d.Location)
		}
		found[name] = true
	}
	for _, name := range []string{"cap-sdk-python", "cap-adapter-" + framework} {
		if !found[name] {
			return fmt.Errorf("%w: %s", errMissingDependency, name)
		}
	}
	return noCordum(nil, names)
}
