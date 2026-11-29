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
	"testing"
	"time"
)

func TestRunBuildTreeHelper(t *testing.T) {
	dir := os.Getenv("CAP_FRAMEWORK_TCK_TREE_HELPER")
	if dir == "" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "parent":
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestRunBuildTreeHelper$", "--", "child")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	case "child":
		runBuildTreeChild(t, dir)
	default:
		t.Fatal("unknown tree helper role")
	}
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
	dir := t.TempDir()
	t.Setenv("CAP_FRAMEWORK_TCK_TREE_HELPER", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runBuild(ctx, errToolchain, dir, exe, "-test.run=^TestRunBuildTreeHelper$", "--", "parent")
		done <- err
	}()
	// Clean up even on the unfixed runner; never use this stop signal before the assertions.
	t.Cleanup(func() {
		if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
			t.Error(err)
		}
		time.Sleep(100 * time.Millisecond)
	})
	address := waitBuildTreeReady(t, dir)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, errToolchain) || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation lost kind/context: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("runBuild did not return after cancellation")
	}
	assertBuildTreeStopped(t, dir, address)
}

func waitBuildTreeReady(t *testing.T, dir string) string {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		address, err := os.ReadFile(filepath.Join(dir, "ready"))
		if err == nil {
			return string(address)
		}
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	t.Fatal("descendant did not signal ready")
	return ""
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
