// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestTLSNATS(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := startTLSNATS(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	other, err := startTLSNATS(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := other.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, role := range []string{"scheduler", "adapter", "shim"} {
		t.Run(role, func(t *testing.T) {
			nc, err := nats.Connect(s.srv.ClientURL(), nats.RootCAs(filepath.Join(s.dir, "ca.pem")),
				nats.ClientCert(filepath.Join(s.dir, role+".pem"), filepath.Join(s.dir, role+"-key.pem")), nats.NoReconnect(), nats.Timeout(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			defer nc.Close()
			js, err := nc.JetStream(nats.MaxWait(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = js.AddStream(&nats.StreamConfig{Name: role, Subjects: []string{role}}); err != nil {
				t.Fatal(err)
			}
			ack, err := js.Publish(role, []byte("ack"))
			if err != nil || ack == nil || ack.Stream != role || ack.Sequence != 1 {
				t.Fatalf("publish: ack=%v err=%v", ack, err)
			}
		})
	}
	for _, tc := range []struct{ name, ca, client string }{
		{"plain", "", ""}, {"wrong-ca", other.dir, s.dir}, {"untrusted-client", s.dir, other.dir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := []nats.Option{nats.NoReconnect(), nats.Timeout(time.Second)}
			if tc.ca != "" {
				opts = append(opts, nats.RootCAs(filepath.Join(tc.ca, "ca.pem")), nats.ClientCert(filepath.Join(tc.client, "shim.pem"), filepath.Join(tc.client, "shim-key.pem")))
			}
			nc, err := nats.Connect(strings.Replace(s.srv.ClientURL(), "tls://", "nats://", 1), opts...)
			if nc != nil {
				nc.Close()
			}
			if err == nil {
				t.Fatal("untrusted connection accepted")
			}
		})
	}
	cancel()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("context did not close server")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.dir); !os.IsNotExist(err) {
		t.Fatalf("run directory remains: %v", err)
	}
}

func TestNoCordum(t *testing.T) {
	for _, tc := range []struct {
		name   string
		module bool
		reject bool
	}{
		{"github.com/cordum-io/cordum", true, true},
		{"github.com/cordum-io/cordum-packs", true, true},
		{"github.com/cordum/cordum", true, true},
		{"github.com/cordum/cordum/sdk", true, true},
		{"github.com/cordum-io/cordum-packs/packs/github", true, true},
		{"github.com/cordum-io/cap/v2/cordum/agent/v1", true, false},
		{"github.com/cordum-io/cordumish", true, false},
		{"cordum-guard", false, true},
		{"CORDUM.Guard", false, true},
		{"cap-sdk-python", false, false},
		{"cap.pb.cordum.agent.v1", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var modules, distributions []string
			if tc.module {
				modules = []string{tc.name}
			} else {
				distributions = []string{tc.name}
			}
			err := noCordum(modules, distributions)
			if (tc.reject && !errors.Is(err, errCordumDependency)) || (!tc.reject && err != nil) {
				t.Fatalf("noCordum = %v, reject=%v", err, tc.reject)
			}
		})
	}
}

func TestGoDependencies(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := checkGoDependencies(ctx, filepath.Join("..", "..")); err != nil {
		t.Fatal(err)
	}
}

func TestMissingInterpreter(t *testing.T) {
	_, err := findPython(context.Background(), filepath.Join(t.TempDir(), "missing-python"))
	if !errors.Is(err, errMissingInterpreter) {
		t.Fatalf("findPython = %v", err)
	}
}

func TestMissingWheelBeforePython(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cap_sdk_python-1-py3-none-any.whl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := installWheels(context.Background(), "never-run-python", "langgraph", dir)
	if !errors.Is(err, errMissingWheel) {
		t.Fatalf("installWheels = %v", err)
	}
}

func TestBuildFailures(t *testing.T) {
	_, err := runBuild(context.Background(), errToolchain, t.TempDir(), "go", "not-a-command")
	if !errors.Is(err, errToolchain) || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("tool failure lost its kind/output: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = runBuild(ctx, errToolchain, t.TempDir(), "go", "version")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, errToolchain) {
		t.Fatalf("cancellation lost: %v", err)
	}
}
