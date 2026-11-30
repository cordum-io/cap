//go:build frameworktck

// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/cordum-io/cap/v2/cordum/agent/v1"
	"github.com/cordum-io/cap/v2/internal/tck"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// One fixture per test process: TLS NATS, cap-reference-scheduler and both
// installed adapters, with a probe-plus-network-trap PYTHONPATH and no LLM.
// TestMain stops it. TestShimNoAdapter stops the adapters, so it is declared last.

var frameworks = []string{"langgraph", "crewai"}

const tenant, schedulerID, clientID, bucket = "tenant-tck", "refsched-tck", "tck-client", "cap-tck-resources"

type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

type fixture struct {
	dir, shimBin, tckBin string
	nats                 *tlsNATS
	venvs, shims         map[string]string // framework -> venv interpreter, shim config file
	adapters             map[string]*proc
	procs                []*proc
}

var (
	fixtureOnce sync.Once
	shared      *fixture
	sharedErr   error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if shared != nil {
		shared.close(code != 0)
	}
	os.Exit(code)
}

func setup(t *testing.T) *fixture {
	t.Helper()
	fixtureOnce.Do(func() {
		shared = &fixture{venvs: map[string]string{}, shims: map[string]string{}, adapters: map[string]*proc{}}
		sharedErr = shared.start()
	})
	if sharedErr != nil {
		t.Fatal(sharedErr)
	}
	return shared
}

func (f *fixture) start() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return err
	}
	python, err := findPython(ctx, os.Getenv("CAP_FRAMEWORK_TCK_PYTHON"))
	if err != nil {
		return err
	}
	if f.dir, err = os.MkdirTemp("", "cap-framework-tck-"); err != nil {
		return err
	}
	scheduler, err := buildScheduler(ctx, root, f.dir)
	if err == nil {
		f.shimBin, err = goBinary(ctx, root, f.dir, "cap-framework-tck")
	}
	if err == nil {
		f.tckBin, err = goBinary(ctx, root, f.dir, "cap-tck")
	}
	for _, fw := range frameworks {
		if err == nil {
			f.venvs[fw], err = buildFramework(ctx, root, python, fw, filepath.Join(root, "adapters", fw, "requirements.lock"), f.dir)
		}
	}
	if err != nil {
		return err
	}
	if f.nats, err = startTLSNATS(context.Background(), f.dir); err != nil { // ctx would stop it when start returns
		return err
	}
	cfg, err := f.writeConfigs()
	if err == nil {
		err = f.createBucket(ctx)
	}
	if err == nil {
		err = f.startScheduler(scheduler, cfg)
	}
	for _, fw := range frameworks {
		if err == nil {
			err = f.startAdapter(root, fw)
		}
	}
	if err != nil {
		return err
	}
	return f.awaitAdapters()
}

func goBinary(ctx context.Context, root, dir, name string) (string, error) {
	path := filepath.Join(dir, name)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	_, err := runBuild(ctx, errToolchain, root, "go", "build", "-o", path, "./cmd/"+name)
	return path, err
}

// writeKey writes a fresh P-256 key pair as PEM files, both mode 0600.
func writeKey(dir, name string) (priv, pub string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", "", err
	}
	priv, pub = filepath.Join(dir, name+".key"), filepath.Join(dir, name+".pub")
	if err = os.WriteFile(priv, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err == nil {
		err = os.WriteFile(pub, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o600)
	}
	return priv, pub, err
}

func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func probes() []string {
	var p []string
	for _, c := range schedulerCases {
		p = append(p, c.probe)
	}
	slices.Sort(p)
	return p
}

// decoy is allowed by the scheduler but is no workload key: it names a probe factory.
func decoy(fw string) string { return fw + "_probes:build_succeed" }

func (f *fixture) pki(name string) string { return filepath.Join(f.nats.dir, name) }

// writeConfigs writes the keys, each framework's files and the scheduler
// configuration, and returns the latter's path. Workers seal events with their
// proof key, so it is also their production signing key.
func (f *fixture) writeConfigs() (string, error) {
	keys := map[string][2]string{}
	for _, name := range append([]string{"signing", "trust", "client"}, frameworks...) {
		priv, pub, err := writeKey(f.dir, name)
		if err != nil {
			return "", err
		}
		keys[name] = [2]string{priv, pub}
	}
	var workers []map[string]any
	var allow []map[string]string
	topics := map[string][]string{}
	for _, fw := range frameworks {
		workers = append(workers, map[string]any{"WorkerID": "wrk-" + fw, "TenantID": tenant, "AgentID": "agent-" + fw,
			"ProofKeyID": "p-" + fw, "ProofKeyFile": keys[fw][1], "SigningKeyFiles": map[string]string{"p-" + fw: keys[fw][1]}})
		topics["job.tck."+fw] = []string{"wrk-" + fw}
		for _, c := range append(probes(), decoy(fw)) {
			allow = append(allow, map[string]string{"TenantID": tenant, "Topic": "job.tck." + fw, "Capability": c})
		}
		if err := f.writeFramework(fw, keys); err != nil {
			return "", err
		}
	}
	path := filepath.Join(f.dir, "scheduler.json")
	return path, writeJSON(path, map[string]any{
		"NATSURL": f.nats.srv.ClientURL(), "TLSCAFile": f.pki("ca.pem"), "TLSCertFile": f.pki("scheduler.pem"), "TLSKeyFile": f.pki("scheduler-key.pem"),
		"SchedulerID": schedulerID, "SigningKeyID": "s1", "SigningKeyFile": keys["signing"][0], "TrustKeyID": "t1", "TrustKeyFile": keys["trust"][0],
		"Workers": workers, "Clients": []map[string]any{{"SenderID": clientID, "TenantID": tenant, "SigningKeyFiles": map[string]string{"c1": keys["client"][1]}}},
		"Allow": allow, "TopicWorkers": topics,
		"Limits": map[string]any{"MaxInputBytes": 65536, "MaxOutputBytes": 65536, "MaxArtifacts": 8,
			"MaxAttempts": 1, "DispatchTimeout": "30s", "RunTimeout": "60s", "MaxRunTimeout": "2m"},
		"MaxPacketBytes": 1 << 16, "MaxConcurrency": 8, "MaxLiveJobs": 512, "MaxChallenges": 16, "ChallengeTTL": "30s", "SessionTTL": "1h"})
}

// writeFramework writes one framework's adapter config, trust file and shim config.
// Each probe is registered under its capability; nothing else is a workload.
func (f *fixture) writeFramework(fw string, keys map[string][2]string) error {
	workloads := map[string]any{}
	for _, p := range probes() {
		factory := fw + "_probes:build_" + strings.ReplaceAll(strings.TrimPrefix(p, "tck-"), "-", "_")
		workloads[p] = map[string]string{"factory": factory, "inputModel": fw + "_probes:ProbeInput"}
	}
	trust := filepath.Join(f.dir, fw+"-trust.json")
	err := writeJSON(trust, map[string]any{"schemaVersion": "cap-adapter-trust/v1", "tenantId": tenant, "agentId": "agent-" + fw,
		"schedulerId": schedulerID, "proofKeyId": "p-" + fw, "proofKeyFile": keys[fw][0],
		"schedulerTrustKeys": map[string]string{"t1": keys["trust"][1]}, "schedulerSigningKeys": map[string]string{"s1": keys["signing"][1]}})
	if err == nil {
		err = writeJSON(filepath.Join(f.dir, fw+"-adapter.json"), map[string]any{"schemaVersion": "cap-adapter-config/v1",
			"topic": "job.tck." + fw, "workerId": "wrk-" + fw, "trustFile": trust,
			"nats":      map[string]string{"url": f.nats.srv.ClientURL(), "caFile": f.pki("ca.pem"), "certFile": f.pki("adapter.pem"), "keyFile": f.pki("adapter-key.pem")},
			"resources": map[string]string{"bucket": bucket},
			"limits":    map[string]int{"maxInputBytes": 65536, "maxOutputBytes": 65536, "maxArtifacts": 8, "maxArtifactBytes": 65536, "maxDeadlineMs": 120000},
			"workloads": workloads})
	}
	if err != nil {
		return err
	}
	f.shims[fw] = filepath.Join(f.dir, fw+"-shim.json")
	return writeJSON(f.shims[fw], shimConfig{NATSURL: f.nats.srv.ClientURL(), CAFile: f.pki("ca.pem"), CertFile: f.pki("shim.pem"),
		KeyFile: f.pki("shim-key.pem"), TenantID: tenant, Topic: "job.tck." + fw, KVBucket: bucket,
		ClientID: clientID, ClientKeyID: "c1", ClientKeyFile: keys["client"][0], SchedulerID: schedulerID, SchedulerKeyID: "s1",
		SchedulerKeyFile: keys["signing"][0], WorkerID: "wrk-" + fw, WorkerKeyID: "p-" + fw, WorkerKeyFile: keys[fw][1],
		Python: f.venvs[fw], Distribution: "cap-adapter-" + fw})
}

func (f *fixture) createBucket(ctx context.Context) error {
	nc, err := nats.Connect(f.nats.srv.ClientURL(), nats.RootCAs(f.pki("ca.pem")), nats.ClientCert(f.pki("shim.pem"), f.pki("shim-key.pem")))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err == nil {
		_, err = js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket, MaxValueSize: 65536, History: 1, Storage: jetstream.MemoryStorage})
	}
	return err
}

// spawn starts exe with its output in <name>.log, which TestMain prints on failure.
func (f *fixture) spawn(name, dir string, env []string, exe string, args ...string) (*proc, error) {
	log, err := os.Create(filepath.Join(f.dir, name+".log"))
	if err != nil {
		return nil, err
	}
	defer log.Close()
	p := &proc{cmd: exec.Command(exe, args...), done: make(chan struct{})}
	p.cmd.Dir, p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = dir, env, log, log
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _ = p.cmd.Wait(); close(p.done) }()
	f.procs = append(f.procs, p)
	return p, nil
}

func (p *proc) stop() {
	if p.cmd.Process.Signal(syscall.SIGTERM) != nil { // unsupported on Windows
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.done:
	case <-time.After(15 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func (f *fixture) startScheduler(bin, cfg string) error {
	if _, err := f.spawn("scheduler", f.dir, nil, bin, "-config", cfg); err != nil {
		return err
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if log, _ := os.ReadFile(filepath.Join(f.dir, "scheduler.log")); bytes.Contains(log, []byte("cap-reference-scheduler: ready")) {
			return nil
		}
	}
	return errors.New("no scheduler ready line within 20s")
}

// startAdapter runs the venv's console script from a fresh directory with an
// absolute PYTHONPATH of the probes and the network trap.
func (f *fixture) startAdapter(root, fw string) error {
	run := filepath.Join(f.dir, "run-"+fw)
	if err := os.Mkdir(run, 0o700); err != nil {
		return err
	}
	exe := filepath.Join(filepath.Dir(f.venvs[fw]), "cap-adapter-"+fw)
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	testdata := filepath.Join(root, "testdata", "adapters")
	env := append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1",
		"PYTHONPATH="+filepath.Join(testdata, "tck-probes")+string(os.PathListSeparator)+filepath.Join(testdata, "nettrap"))
	p, err := f.spawn(fw, run, env, exe, "--config", filepath.Join(f.dir, fw+"-adapter.json"))
	f.adapters[fw] = p
	return err
}

// awaitAdapters waits for each adapter's first verified tck-succeed job: the
// scheduler holds the job until the worker's handshake makes it active.
func (f *fixture) awaitAdapters() error {
	for _, fw := range frameworks {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		go func() {
			select {
			case <-f.adapters[fw].done:
				cancel()
			case <-ctx.Done():
			}
		}()
		o, err := f.drive(ctx, fw, "tck-succeed", "{}", false)
		cancel()
		if err != nil {
			return fmt.Errorf("%s adapter not ready (exited: %v): %w", fw, f.adapters[fw].cmd.ProcessState != nil, err)
		}
		if got := o.results[0].GetStatus(); got != agentv1.JobStatus_JOB_STATUS_SUCCEEDED {
			return fmt.Errorf("%s warm-up job: %s", fw, got)
		}
	}
	return nil
}

func (f *fixture) drive(ctx context.Context, fw, capability, input string, cancel bool) (*observed, error) {
	s, err := newShim(ctx, f.shims[fw])
	if err != nil {
		return nil, err
	}
	defer s.nc.Close()
	return s.drive(ctx, capability, []byte(input), cancel)
}

func (f *fixture) close(dump bool) {
	for _, p := range slices.Backward(f.procs) {
		p.stop()
	}
	if f.nats != nil {
		_ = f.nats.Close()
	}
	if logs, _ := filepath.Glob(filepath.Join(f.dir, "*.log")); dump && f.dir != "" {
		for _, path := range logs {
			data, _ := os.ReadFile(path)
			fmt.Fprintf(os.Stderr, "=== %s (tail)\n%s\n", filepath.Base(path), data[max(0, len(data)-4000):])
		}
	}
	_ = os.RemoveAll(f.dir)
}

type suiteRun struct{ suite, profile string }

var injectedRuns = []suiteRun{{"core-lifecycle.json", "core"}, {"core-cancellation.json", "core"},
	{"core-malformed.json", "core"}, {"core-duplicates.json", "cap-production"}, {"core-retries.json", "cap-production"}}

// statuses logs each cap-tck report and returns every case's status.
func (f *fixture) statuses(t *testing.T, fw string, runs []suiteRun) map[string]tck.Status {
	t.Helper()
	got := map[string]tck.Status{}
	for _, run := range runs {
		out := filepath.Join(t.TempDir(), "report.json")
		output, err := exec.Command(f.tckBin, "run", "--suite", filepath.Join(shippedScenarios, run.suite), "--profile", run.profile,
			"--adapter", "shim="+f.shimBin+"|__shim|--config|"+f.shims[fw], "--json", out).CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		data, err := os.ReadFile(out)
		var report tck.Report
		if err == nil {
			err = json.Unmarshal(data, &report)
		}
		if err != nil {
			t.Fatalf("%s report: %v\n%s", run.suite, err, output)
		}
		t.Logf("REPORT %s %s\n%s", fw, run.suite, data)
		for _, c := range report.Cases {
			got[c.ID] = c.Status
		}
	}
	return got
}

// TestShim (DoD 1): cap-tck drives each installed adapter through the shim and
// the scheduler over TLS NATS, and all 28 worker cases PASS.
func TestShim(t *testing.T) {
	f := setup(t)
	for _, fw := range frameworks {
		t.Run(fw, func(t *testing.T) {
			got := f.statuses(t, fw, injectedRuns)
			for _, id := range workerCases {
				if got[id] != tck.StatusPass {
					t.Errorf("%s: %q, want PASS", id, got[id])
				}
			}
		})
	}
}

// TestProbes (DoD 4): each probe emits invoked first and returns its own outcome
// although its input names another workload and factory. A capability naming a
// probe factory is no workload key, so the adapter fails it without running it.
func TestProbes(t *testing.T) {
	f := setup(t)
	for _, fw := range frameworks {
		t.Run(fw, func(t *testing.T) {
			for _, c := range schedulerCases {
				other := map[bool]string{false: "tck-fail", true: "tck-succeed"}[c.probe == "tck-fail"]
				o := f.mustDrive(t, fw, c.probe, fmt.Sprintf(`{"capability":%q,"factory":%q}`, other, decoy(fw)), c.cancel)
				if why := c.judge(o); why != "" {
					t.Errorf("%s: %s %v", c.probe, why, o.evidence())
				}
			}
			o := f.mustDrive(t, fw, decoy(fw), `{"capability":"tck-succeed"}`, false)
			if r := o.results[0]; len(o.progress) != 0 || len(o.results) != 1 || r.GetStatus() != agentv1.JobStatus_JOB_STATUS_FAILED ||
				r.GetErrorCodeEnum() != agentv1.ErrorCode_ERROR_CODE_JOB_NOT_FOUND {
				t.Errorf("decoy %s ran: %v %s", decoy(fw), o.evidence(), r.GetErrorCodeEnum())
			}
		})
	}
}

func (f *fixture) mustDrive(t *testing.T, fw, capability, input string, cancel bool) *observed {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	o, err := f.drive(ctx, fw, capability, input, cancel)
	if err != nil {
		t.Fatalf("%s: %v", capability, err)
	}
	return o
}

// TestShimNoAdapter (DoD 2): with both adapters stopped, none of the six cases PASS.
func TestShimNoAdapter(t *testing.T) {
	f := setup(t)
	for _, fw := range frameworks {
		f.adapters[fw].stop()
	}
	for _, fw := range frameworks {
		t.Run(fw, func(t *testing.T) {
			t.Parallel()
			got := f.statuses(t, fw, injectedRuns[:2])
			for id := range schedulerCases {
				if got[id] == tck.StatusPass || got[id] == "" {
					t.Errorf("%s: %q without an adapter", id, got[id])
				}
			}
		})
	}
}
