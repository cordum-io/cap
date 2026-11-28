// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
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
