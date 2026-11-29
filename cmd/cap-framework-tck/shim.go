// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"time"

	"github.com/cordum-io/cap/v2/internal/referencescheduler"
	"github.com/cordum-io/cap/v2/internal/resourcekv"
	"github.com/cordum-io/cap/v2/internal/tck"
	capsdk "github.com/cordum-io/cap/v2/sdk/go"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// shimConfig is the harness-owned __shim configuration. Unknown keys are refused
// and every field is required. The worker key is the adapter's worker-trust proof
// key, which cap-sdk-python seals production events with.
type shimConfig struct {
	NATSURL          string `json:"natsUrl"`
	CAFile           string `json:"caFile"`
	CertFile         string `json:"certFile"`
	KeyFile          string `json:"keyFile"`
	TenantID         string `json:"tenantId"`
	Topic            string `json:"topic"`
	KVBucket         string `json:"kvBucket"`
	ClientID         string `json:"clientId"`
	ClientKeyID      string `json:"clientKeyId"`
	ClientKeyFile    string `json:"clientKeyFile"`
	SchedulerID      string `json:"schedulerId"`
	SchedulerKeyID   string `json:"schedulerKeyId"`
	SchedulerKeyFile string `json:"schedulerKeyFile"`
	WorkerID         string `json:"workerId"`
	WorkerKeyID      string `json:"workerKeyId"`
	WorkerKeyFile    string `json:"workerKeyFile"`
	Python           string `json:"python"`
	Distribution     string `json:"distribution"`
}

// shim drives one installed framework adapter through cap-reference-scheduler.
type shim struct {
	cfg                         shimConfig
	nc                          *nats.Conn
	registry                    *capsdk.ResourceRegistry
	client                      *ecdsa.PrivateKey
	schedulerTrust, workerTrust capsdk.ProductionTrustStore // Audience is set per subject
}

// runShim speaks adapter-v1 on stdin/stdout. A startup failure exits non-zero
// before any handshake is sent.
func runShim(args []string, stdin io.Reader, stdout io.Writer) int {
	fs := flag.NewFlagSet("__shim", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	config := fs.String("config", "", "shim configuration JSON file")
	if err := fs.Parse(args); err != nil || *config == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: cap-framework-tck __shim --config <file>")
		return 2
	}
	ctx := context.Background()
	s, err := newShim(ctx, *config)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cap-framework-tck __shim: %v\n", err)
		return 1
	}
	defer s.nc.Close()
	sdk, err := s.sdk(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cap-framework-tck __shim: %v\n", err)
		return 1
	}
	enc := json.NewEncoder(stdout)
	sc := bufio.NewScanner(stdin)
	sc.Buffer(make([]byte, 0, 64*1024), tck.MaxLineBytes)
	if cmd, ok := nextCommand(sc); !ok || cmd.Type != tck.MsgHello {
		return 1
	}
	if enc.Encode(tck.AdapterMessage{Type: tck.MsgHandshake, ProtocolVersion: tck.ProtocolVersion, Role: tck.RoleWorker,
		Transport: "nats", Profiles: []string{"core"}, SDK: sdk}) != nil {
		return 1
	}
	for {
		cmd, ok := nextCommand(sc)
		if !ok || cmd.Type == tck.MsgBye {
			return 0
		}
		if cmd.Type != tck.MsgRun {
			continue
		}
		res := s.runCase(ctx, cmd.Scenario)
		res.Type, res.ID = tck.MsgResult, cmd.ID
		if enc.Encode(res) != nil {
			return 1
		}
	}
}

func nextCommand(sc *bufio.Scanner) (tck.Command, bool) {
	for sc.Scan() {
		var c tck.Command
		if json.Unmarshal(sc.Bytes(), &c) == nil {
			return c, true
		}
	}
	return tck.Command{}, false
}

func loadShimConfig(path string) (shimConfig, error) {
	var c shimConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("shim config: %w", err)
	}
	v := reflect.ValueOf(c)
	for i := range v.NumField() {
		if v.Field(i).String() == "" {
			return c, fmt.Errorf("shim config: %s is required", v.Type().Field(i).Tag.Get("json"))
		}
	}
	return c, nil
}

// newShim loads the keys, TLS files and NATS connection, as cmd/cap-reference-submit does.
func newShim(ctx context.Context, path string) (_ *shim, err error) {
	cfg, err := loadShimConfig(path)
	if err != nil {
		return nil, err
	}
	s := &shim{cfg: cfg, client: referencescheduler.ReadPrivateKey(cfg.ClientKeyFile)}
	scheduler, worker := referencescheduler.ReadPublicKey(cfg.SchedulerKeyFile), referencescheduler.ReadPublicKey(cfg.WorkerKeyFile)
	if s.client == nil || scheduler == nil || worker == nil {
		return nil, errors.New("shim config: clientKeyFile must be a P-256 private key PEM, schedulerKeyFile and workerKeyFile P-256 public key PEMs")
	}
	s.schedulerTrust = capsdk.ProductionTrustStore{Tenant: cfg.TenantID, Sender: cfg.SchedulerID,
		PublicKeys: map[string]*ecdsa.PublicKey{cfg.SchedulerKeyID: scheduler}}
	s.workerTrust = capsdk.ProductionTrustStore{Tenant: cfg.TenantID, Sender: cfg.WorkerID,
		PublicKeys: map[string]*ecdsa.PublicKey{cfg.WorkerKeyID: worker}}
	tc, err := referencescheduler.RuntimeConfig{NATSURL: cfg.NATSURL, TLSCAFile: cfg.CAFile, TLSCertFile: cfg.CertFile,
		TLSKeyFile: cfg.KeyFile}.ResolveTransport() // never nil: DevPlaintextLoopback stays false
	if err != nil {
		return nil, err
	}
	if s.nc, err = nats.Connect(cfg.NATSURL, nats.Name("cap-framework-tck-shim"), nats.Secure(tc),
		nats.Timeout(5*time.Second), nats.IgnoreDiscoveredServers()); err != nil {
		return nil, fmt.Errorf("NATS: %w", err)
	}
	defer func() {
		if err != nil {
			s.nc.Close()
		}
	}()
	js, err := jetstream.New(s.nc)
	if err != nil {
		return nil, err
	}
	kv, err := js.KeyValue(ctx, cfg.KVBucket)
	if err != nil {
		return nil, fmt.Errorf("kvBucket: %w", err)
	}
	backend, err := resourcekv.New(ctx, kv)
	if err != nil {
		return nil, err
	}
	if s.registry, err = capsdk.NewResourceRegistry(nil, backend.Registration()); err != nil {
		return nil, err
	}
	return s, nil
}

// sdk names the installed adapter as "<distribution> <version>" from the venv's wheel metadata.
func (s *shim) sdk(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.cfg.Python, "-I", "-c",
		"import importlib.metadata as m, sys; print(m.version(sys.argv[1]))", s.cfg.Distribution)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	version := strings.TrimSpace(string(out))
	if err != nil || version == "" || strings.ContainsAny(version, " \t\r\n") {
		return "", fmt.Errorf("version of %s: %w", s.cfg.Distribution, errors.Join(err, ctx.Err()))
	}
	return s.cfg.Distribution + " " + version, nil
}

// runCase reports the outcome of one scenario. Cases this shim does not drive
// report UNSUPPORTED; the injected cases belong to task-4a5bd782.
func (s *shim) runCase(_ context.Context, _ string) tck.AdapterMessage {
	return tck.AdapterMessage{Status: tck.StatusUnsupported, Detail: "not driven by this shim"}
}
