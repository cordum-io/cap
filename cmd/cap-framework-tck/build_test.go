// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestRunBuildTreeHelper(t *testing.T) {
	dir := os.Getenv("CAP_FRAMEWORK_TCK_TREE_HELPER")
	if dir == "" {
		return
	}
	switch role := os.Args[len(os.Args)-1]; role {
	case "parent", "exiting-parent":
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestRunBuildTreeHelper$", "--", "child")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if role == "exiting-parent" {
			runExitingBuildParent(t, dir, cmd)
			return
		}
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	case "child":
		runBuildTreeChild(t, dir)
	default:
		t.Fatal("unknown tree helper role")
	}
}

// runExitingBuildParent acts like a build wrapper that exits, once told to,
// while the backend it started still holds the inherited output pipes.
func runExitingBuildParent(t *testing.T, dir string, child *exec.Cmd) {
	t.Helper()
	// Written before the child starts, so it is complete once the child is ready.
	if err := os.WriteFile(filepath.Join(dir, "parent"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	waitBuildTreeFile(t, dir, "exit")
}

func runBuildTreeChild(t *testing.T, dir string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	if err := os.WriteFile(filepath.Join(dir, "heartbeat"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(dir, "ready")
	if err := os.WriteFile(ready+".tmp", []byte(listener.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(ready+".tmp", ready); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
			return
		}
		f, err := os.OpenFile(filepath.Join(dir, "heartbeat"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := f.Write([]byte("."))
		if err := errors.Join(writeErr, f.Close()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunBuildCancelKillsTree(t *testing.T) {
	dir, cancel, done := startBuildTree(t, "parent")
	address := waitBuildTreeFile(t, dir, "ready")
	cancel()
	assertBuildCancelled(t, done)
	assertBuildTreeStopped(t, dir, address)
}

// exec stops watching the context once the direct child is reaped, but a
// descendant can still hold the output pipes; cancelling must end it too.
func TestRunBuildCancelAfterParentExit(t *testing.T) {
	dir, cancel, done := startBuildTree(t, "exiting-parent")
	address := waitBuildTreeFile(t, dir, "ready")
	waitBuildParentExited(t, dir)
	select {
	case err := <-done:
		t.Fatalf("runBuild returned while a descendant held its pipes: %v", err)
	default:
	}
	cancel()
	assertBuildCancelled(t, done)
	assertBuildTreeStopped(t, dir, address)
}

// startBuildTree runs the tree helper in role under runBuild and returns its
// directory, the cancel function and runBuild's result.
func startBuildTree(t *testing.T, role string) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CAP_FRAMEWORK_TCK_TREE_HELPER", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runBuild(ctx, errToolchain, dir, exe, "-test.run=^TestRunBuildTreeHelper$", "--", role)
		done <- err
	}()
	// Clean up even on the unfixed runner; never use this stop signal before the assertions.
	t.Cleanup(func() {
		if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
			t.Error(err)
		}
		time.Sleep(100 * time.Millisecond)
	})
	t.Cleanup(cancel)
	return dir, cancel, done
}

// assertBuildCancelled requires that the cancellation, not the WaitDelay
// fallback, ended runBuild, and that the error keeps its kind and context.
func assertBuildCancelled(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, errToolchain) || !errors.Is(err, context.Canceled) || errors.Is(err, exec.ErrWaitDelay) {
			t.Errorf("cancellation lost kind/context or waited out WaitDelay: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("runBuild did not return after cancellation")
	}
}

func waitBuildTreeFile(t *testing.T, dir, name string) string {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil {
			return string(content)
		}
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	t.Fatalf("tree helper did not write %s", name)
	return ""
}

// waitBuildParentExited lets the exiting parent go and waits until it has
// exited and, on Unix, been reaped by runBuild.
func waitBuildParentExited(t *testing.T, dir string) {
	t.Helper()
	pid, err := strconv.Atoi(waitBuildTreeFile(t, dir, "parent"))
	if err != nil {
		t.Fatal(err)
	}
	// The parent is alive until it sees the exit file, so pid is still its own.
	parent, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Release()
	if err := os.WriteFile(filepath.Join(dir, "exit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		// Windows can wait on any process handle.
		if _, err := parent.Wait(); err != nil {
			t.Fatal(err)
		}
	} else {
		waitBuildParentReaped(t, parent)
	}
	// Let runBuild's Wait move on from the exited parent before the caller cancels.
	time.Sleep(200 * time.Millisecond)
}

// waitBuildParentReaped polls signal 0, which succeeds until the parent is
// reaped, zombie included, and then reports ErrProcessDone.
func waitBuildParentReaped(t *testing.T, parent *os.Process) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		err := parent.Signal(syscall.Signal(0))
		if errors.Is(err, os.ErrProcessDone) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("build parent was not reaped")
}

func assertBuildTreeStopped(t *testing.T, dir, address string) {
	t.Helper()
	time.Sleep(time.Second)
	before, err := os.Stat(filepath.Join(dir, "heartbeat"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	after, err := os.Stat(filepath.Join(dir, "heartbeat"))
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Errorf("descendant still writes after cancellation: %d -> %d", before.Size(), after.Size())
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err != nil {
			return
		}
		conn.Close()
	}
	t.Error("descendant still listening after cancellation")
}

func TestRunBuildStartFailure(t *testing.T) {
	dir := t.TempDir()
	_, err := runBuild(context.Background(), errToolchain, dir, filepath.Join(dir, "missing-build-tool"))
	if !errors.Is(err, errToolchain) || (!errors.Is(err, os.ErrNotExist) && !errors.Is(err, exec.ErrNotFound)) {
		t.Fatalf("startup failure lost kind/cause: %v", err)
	}
}

func TestRunBuildEarlyCancel(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, delay := range []time.Duration{0, time.Millisecond, 10 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CAP_FRAMEWORK_TCK_TREE_HELPER", dir)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timer := time.AfterFunc(delay, cancel)
			defer timer.Stop()
			_, err := runBuild(ctx, errToolchain, dir, exe, "-test.run=^TestRunBuildTreeHelper$", "--", "child")
			if !errors.Is(err, errToolchain) || !errors.Is(err, context.Canceled) {
				t.Fatalf("early cancellation lost kind/context: %v", err)
			}
		})
	}
}
