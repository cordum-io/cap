// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/cordum-io/cap/v2/cordum/agent/v1"
	"github.com/cordum-io/cap/v2/internal/referencescheduler"
	"github.com/cordum-io/cap/v2/internal/resourcekv"
	"github.com/cordum-io/cap/v2/internal/tck"
	capsdk "github.com/cordum-io/cap/v2/sdk/go"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// shimConfig is the harness-owned __shim configuration, written with camelCase
// keys (natsUrl, caFile, ...). Unknown keys are refused and every field is
// required. The worker key is the adapter's worker-trust proof key, which
// cap-sdk-python seals production events with.
type shimConfig struct {
	NATSURL, CAFile, CertFile, KeyFile            string
	TenantID, Topic, KVBucket                     string
	ClientID, ClientKeyID, ClientKeyFile          string // P-256 private key PEM
	SchedulerID, SchedulerKeyID, SchedulerKeyFile string // P-256 private key PEM
	WorkerID, WorkerKeyID, WorkerKeyFile          string // P-256 public key PEM
	Python, Distribution                          string // the framework venv interpreter, cap-adapter-<fw>
}

// shim drives one installed framework adapter through cap-reference-scheduler.
type shim struct {
	cfg                         shimConfig
	nc                          *nats.Conn
	registry                    *capsdk.ResourceRegistry
	client, scheduler           *ecdsa.PrivateKey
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
	ctx, sdk := context.Background(), ""
	s, err := newShim(ctx, *config)
	if err == nil {
		defer s.nc.Close()
		sdk, err = s.sdk(ctx)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "cap-framework-tck __shim: %v\n", err)
		return 1
	}
	enc, sc := json.NewEncoder(stdout), bufio.NewScanner(stdin)
	sc.Buffer(make([]byte, 0, 64*1024), tck.MaxLineBytes)
	if cmd, ok := nextCommand(sc); !ok || cmd.Type != tck.MsgHello || enc.Encode(tck.AdapterMessage{Type: tck.MsgHandshake,
		ProtocolVersion: tck.ProtocolVersion, Role: tck.RoleWorker, Transport: "nats", Profiles: []string{"core", "cap-production"}, SDK: sdk}) != nil {
		return 1
	}
	for {
		cmd, ok := nextCommand(sc)
		if !ok || cmd.Type == tck.MsgBye {
			return 0
		}
		if cmd.Type == tck.MsgRun {
			res := s.runCase(ctx, cmd.Scenario, cmd.Params)
			if res.Type, res.ID = tck.MsgResult, cmd.ID; enc.Encode(res) != nil {
				return 1
			}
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

func loadShimConfig(path string) (c shimConfig, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("shim config: %w", err)
	}
	for v, i := reflect.ValueOf(c), 0; i < v.NumField(); i++ {
		if v.Field(i).String() == "" {
			return c, fmt.Errorf("shim config: %s is required", v.Type().Field(i).Name)
		}
	}
	return c, nil
}

// newShim loads the keys, the TLS files and the NATS connection, as cmd/cap-reference-submit does.
func newShim(ctx context.Context, path string) (_ *shim, err error) {
	cfg, err := loadShimConfig(path)
	if err != nil {
		return nil, err
	}
	s := &shim{cfg: cfg, client: referencescheduler.ReadPrivateKey(cfg.ClientKeyFile), scheduler: referencescheduler.ReadPrivateKey(cfg.SchedulerKeyFile)}
	worker := referencescheduler.ReadPublicKey(cfg.WorkerKeyFile)
	if s.client == nil || s.scheduler == nil || worker == nil {
		return nil, errors.New("shim config: a key file is not the P-256 PEM it must be")
	}
	s.schedulerTrust = capsdk.ProductionTrustStore{Tenant: cfg.TenantID, Sender: cfg.SchedulerID, PublicKeys: map[string]*ecdsa.PublicKey{cfg.SchedulerKeyID: &s.scheduler.PublicKey}}
	s.workerTrust = capsdk.ProductionTrustStore{Tenant: cfg.TenantID, Sender: cfg.WorkerID, PublicKeys: map[string]*ecdsa.PublicKey{cfg.WorkerKeyID: worker}}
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
		return nil, fmt.Errorf("KVBucket: %w", err)
	}
	backend, err := resourcekv.New(ctx, kv)
	if err == nil {
		s.registry, err = capsdk.NewResourceRegistry(nil, backend.Registration())
	}
	return s, err
}

// sdk names the installed adapter as "<distribution> <version>" from the venv's wheel metadata.
func (s *shim) sdk(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.cfg.Python, "-I", "-c", "import importlib.metadata as m, sys; print(m.version(sys.argv[1]))", s.cfg.Distribution)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if version := strings.TrimSpace(string(out)); err == nil && version != "" && !strings.ContainsAny(version, " \t\r\n") {
		return s.cfg.Distribution + " " + version, nil
	}
	return "", fmt.Errorf("version of %s: %w", s.cfg.Distribution, errors.Join(err, ctx.Err()))
}

const (
	caseTimeout = 20 * time.Second       // under cap-tck's default 30 s per-case deadline
	quietWindow = 500 * time.Millisecond // after the barrier job's terminal
	invoked     = "invoked"              // every probe's first progress marker
)

var errCaseTimeout = errors.New("timed out")

// schedulerCase is one case submitted through cap-reference-scheduler, whose
// Limits.MaxAttempts the harness sets to 1.
type schedulerCase struct {
	probe    string
	want     agentv1.JobStatus // the worker's own verified result, not the scheduler's terminal
	progress int               // verified RUNNING progress packets, the first being invoked
	cancel   bool              // send a client cancel once progress is seen
}

var schedulerCases = map[string]schedulerCase{
	"lifecycle/worker-running-to-succeeded":        {"tck-succeed", agentv1.JobStatus_JOB_STATUS_SUCCEEDED, 1, false},
	"lifecycle/worker-running-to-failed":           {"tck-fail", agentv1.JobStatus_JOB_STATUS_FAILED, 1, false},
	"lifecycle/worker-running-to-failed-retryable": {"tck-fail-retryable", agentv1.JobStatus_JOB_STATUS_FAILED_RETRYABLE, 1, false},
	"lifecycle/worker-running-to-failed-fatal":     {"tck-fail-fatal", agentv1.JobStatus_JOB_STATUS_FAILED_FATAL, 1, false},
	"lifecycle/worker-same-state-idempotent":       {"tck-progress-twice", agentv1.JobStatus_JOB_STATUS_SUCCEEDED, 2, false},
	"cancellation/worker-honors-cancel":            {"tck-wait-for-cancel", agentv1.JobStatus_JOB_STATUS_CANCELLED, 1, true},
}

// runCase reports one scenario's outcome from verified traffic only. Cases this
// shim does not drive report UNSUPPORTED.
func (s *shim) runCase(ctx context.Context, id string, params map[string]string) tck.AdapterMessage {
	c, ok := schedulerCases[id]
	if !ok && !slices.Contains(workerCases, id) {
		return tck.AdapterMessage{Status: tck.StatusUnsupported, Detail: "not driven by this shim"}
	}
	ctx, cancel := context.WithTimeout(ctx, caseTimeout)
	defer cancel()
	var o *observed
	var err error
	var why string
	if ok {
		o, err = s.drive(ctx, c.probe, []byte("{}"), c.cancel)
		if err == nil {
			why = c.judge(o)
		}
	} else {
		o, why, err = s.driveInjected(ctx, id, params)
	}
	switch {
	case errors.Is(err, errCaseTimeout): // o is set: timeouts only arise after the submit
		return tck.AdapterMessage{Status: tck.StatusFail, Detail: err.Error(), Evidence: o.evidence()}
	case err != nil:
		return tck.AdapterMessage{Status: tck.StatusError, Detail: err.Error()}
	case why != "":
		return tck.AdapterMessage{Status: tck.StatusFail, Detail: why, Evidence: o.evidence()}
	}
	return tck.AdapterMessage{Status: tck.StatusPass, Evidence: o.evidence()}
}

// judge returns why the job's verified traffic fails the case, or "" for a PASS.
// drive has already required a verified scheduler terminal and the barrier.
func (c schedulerCase) judge(o *observed) string {
	switch {
	case len(o.progress) == 0 || o.progress[0] != invoked:
		return "first verified progress is not " + invoked
	case slices.Contains(o.progress[1:], invoked):
		return invoked + " seen more than once"
	case len(o.progress) != c.progress || slices.ContainsFunc(o.progress, func(m string) bool { return strings.HasPrefix(m, "!") }):
		return fmt.Sprintf("want %d RUNNING progress packets, got %q", c.progress, o.progress)
	case len(o.results) != 1:
		return fmt.Sprintf("want one verified worker result, got %d", len(o.results))
	case o.results[0].GetStatus() != c.want:
		return fmt.Sprintf("worker result %s, want %s", o.results[0].GetStatus(), c.want)
	}
	return ""
}

// observed is the verified traffic of one job.
type observed struct {
	progress []string             // RUNNING progress messages; any other status is "!<status>"
	attempts []uint64             // each progress marker's dispatch attempt
	results  []*agentv1.JobResult // worker results
	terminal *agentv1.JobResult   // the first scheduler terminal
}

func (o *observed) evidence() map[string]string {
	results := make([]string, len(o.results))
	for i, r := range o.results {
		results[i] = r.GetStatus().String()
	}
	return map[string]string{"progress": strings.Join(o.progress, ","), "workerResults": strings.Join(results, ","),
		"terminal": o.terminal.GetStatus().String(), "progressAttempts": fmt.Sprint(o.attempts)}
}

// drive submits capability with input and, when asked, cancels it once progress
// is seen. It waits for the worker's result and the scheduler's terminal, then for
// the barrier: a fresh tck-succeed job's terminal and a quiet window, during which
// any further packet for the job is still recorded.
func (s *shim) drive(ctx context.Context, capability string, input []byte, cancel bool) (*observed, error) {
	w, err := s.watch()
	if err != nil {
		return nil, err
	}
	defer w.close()
	id, err := s.submit(ctx, capability, input)
	if err != nil {
		return nil, err
	}
	o := w.job(id)
	if cancel {
		if err := w.until(ctx, "progress to cancel", func() bool { return len(o.progress) > 0 || len(o.results) > 0 }); err != nil {
			return o, err
		}
		if _, err := s.publish(referencescheduler.SubjectClientCancel, &agentv1.BusPacket{
			Payload: &agentv1.BusPacket_JobCancel{JobCancel: &agentv1.JobCancel{JobId: id, RequestedBy: s.cfg.ClientID}}}); err != nil {
			return o, err
		}
	}
	if err := w.until(ctx, "the worker result and the terminal", func() bool { return len(o.results) > 0 && o.terminal != nil }); err != nil {
		return o, err
	}
	_, err = s.barrier(ctx, w)
	return o, err
}

// barrier requires success, not merely a terminal from a dead or broken adapter.
func (s *shim) barrier(ctx context.Context, w *watch) (string, error) {
	barrier, err := s.submit(ctx, "tck-succeed", []byte("{}"))
	if err != nil {
		return barrier, err
	}
	if err := w.until(ctx, "the barrier terminal", func() bool { return w.job(barrier).terminal != nil }); err != nil {
		return barrier, err
	}
	if status := w.job(barrier).terminal.GetStatus(); status != agentv1.JobStatus_JOB_STATUS_SUCCEEDED {
		return barrier, fmt.Errorf("barrier terminal: %s", status)
	}
	quiet, stop := context.WithTimeout(ctx, quietWindow)
	defer stop()
	if _ = w.until(quiet, "", func() bool { return false }); ctx.Err() != nil {
		return barrier, fmt.Errorf("%w in the quiet window", errCaseTimeout)
	}
	return barrier, nil
}

// watch records worker progress and results and scheduler terminals by job.
type watch struct {
	s    *shim
	msgs chan *nats.Msg
	subs []*nats.Subscription
	jobs map[string]*observed
}

func (s *shim) watch() (*watch, error) {
	w := &watch{s: s, msgs: make(chan *nats.Msg, 256), jobs: map[string]*observed{}}
	for _, subject := range []string{referencescheduler.SubjectProgress, referencescheduler.SubjectResult, referencescheduler.SubjectTerminal} {
		sub, err := s.nc.ChanSubscribe(subject, w.msgs)
		if err != nil {
			w.close()
			return nil, fmt.Errorf("subscribe %s: %w", subject, err)
		}
		w.subs = append(w.subs, sub)
	}
	if err := s.nc.Flush(); err != nil { // the subscriptions exist before anything is published
		w.close()
		return nil, fmt.Errorf("flush: %w", err)
	}
	return w, nil
}

func (w *watch) close() {
	for _, sub := range w.subs {
		_ = sub.Unsubscribe()
	}
}

func (w *watch) job(id string) *observed {
	if w.jobs[id] == nil {
		w.jobs[id] = &observed{}
	}
	return w.jobs[id]
}

// until records traffic until done reports true or ctx ends.
func (w *watch) until(ctx context.Context, what string, done func() bool) error {
	for !done() {
		select {
		case m := <-w.msgs:
			w.record(m)
		case <-ctx.Done():
			return fmt.Errorf("%w waiting for %s", errCaseTimeout, what)
		}
	}
	return nil
}

// record files one packet under its job only after verifying it with the
// worker's key (progress, results) or the scheduler's key (terminals), with the
// actual subject as audience. An unverified packet is never counted.
func (w *watch) record(m *nats.Msg) {
	trust := w.s.workerTrust
	if m.Subject == referencescheduler.SubjectTerminal {
		trust = w.s.schedulerTrust
	}
	trust.Audience = m.Subject
	v, err := capsdk.VerifyTrustedProductionPacket(m.Data, trust)
	if err != nil {
		return
	}
	switch p := v.Packet(); m.Subject {
	case referencescheduler.SubjectProgress:
		marker := p.GetJobProgress().GetMessage()
		if status := p.GetJobProgress().GetStatus(); status != agentv1.JobStatus_JOB_STATUS_RUNNING {
			marker = "!" + status.String()
		}
		o := w.job(p.GetJobProgress().GetJobId())
		o.progress = append(o.progress, marker)
		o.attempts = append(o.attempts, p.GetJobProgress().GetDispatch().GetAttempt())
	case referencescheduler.SubjectResult:
		o := w.job(p.GetJobResult().GetJobId())
		o.results = append(o.results, p.GetJobResult())
	default:
		if o := w.job(p.GetJobResult().GetJobId()); o.terminal == nil {
			o.terminal = p.GetJobResult()
		}
	}
}

// submit stores input, then publishes a client-signed JobRequest for capability,
// as cmd/cap-reference-submit does. The request mirrors the packet identity,
// which cap-sdk-python binds its events to. It returns the fresh job id.
func (s *shim) submit(ctx context.Context, capability string, input []byte) (string, error) {
	r, err := s.request(ctx, capability, input)
	if err != nil {
		return "", err
	}
	_, err = s.publish(referencescheduler.SubjectSubmit, &agentv1.BusPacket{Payload: &agentv1.BusPacket_JobRequest{JobRequest: r}})
	return r.JobId, err
}

func (s *shim) request(ctx context.Context, capability string, input []byte) (*agentv1.JobRequest, error) {
	id := "tck-" + rand.Text()
	ref, err := s.registry.ExternalizeBytes(ctx, resourcekv.ResolverID, input, "application/json", "job-context",
		time.Now().Add(time.Minute), capsdk.TrustedResourceContext{TenantID: s.cfg.TenantID, JobID: id})
	if err != nil {
		return nil, fmt.Errorf("externalize input: %w", err)
	}
	return &agentv1.JobRequest{JobId: id, Topic: s.cfg.Topic, ContextRef: ref, Identity: &agentv1.IdentityBinding{TenantId: s.cfg.TenantID},
		Meta: &agentv1.JobMetadata{Capability: capability}}, nil
}

func (s *shim) inject(r *agentv1.JobRequest) ([]byte, error) {
	return s.publish(referencescheduler.WorkerSubject(s.cfg.WorkerID), &agentv1.BusPacket{Payload: &agentv1.BusPacket_JobRequest{JobRequest: r}})
}

func (s *shim) dispatch(params map[string]string) (*agentv1.DispatchIdentity, error) {
	attempt, err := strconv.ParseUint(params["attempt"], 10, 64)
	if err != nil || attempt == 0 || params["dispatchId"] == "" || params["assignedWorkerId"] == "" {
		return nil, errors.New("invalid injected dispatch params")
	}
	worker := "tck-unknown-" + params["assignedWorkerId"]
	if params["assignedWorkerId"] == "wrk-1" {
		worker = s.cfg.WorkerID
	}
	return &agentv1.DispatchIdentity{DispatchId: params["dispatchId"], Attempt: attempt, AssignedWorkerId: worker}, nil
}

func (s *shim) cancelInjected(r *agentv1.JobRequest) error {
	_, err := s.publish(referencescheduler.SubjectCancel, &agentv1.BusPacket{Payload: &agentv1.BusPacket_JobCancel{
		JobCancel: &agentv1.JobCancel{JobId: r.JobId, Dispatch: r.Dispatch, RequestedBy: s.cfg.SchedulerID}}})
	return err
}

// seal gives each delivery a fresh message id, including exact dispatch redeliveries.
func (s *shim) seal(subject string, p *agentv1.BusPacket) ([]byte, error) {
	sender, keyID, key := s.cfg.ClientID, s.cfg.ClientKeyID, s.client
	if subject == referencescheduler.WorkerSubject(s.cfg.WorkerID) || subject == referencescheduler.SubjectCancel {
		sender, keyID, key = s.cfg.SchedulerID, s.cfg.SchedulerKeyID, s.scheduler
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails since Go 1.24
	p.TraceId, p.SenderId, p.ProtocolVersion, p.CreatedAt = hex.EncodeToString(id), sender, capsdk.DefaultProtocolVersion, timestamppb.Now()
	p.Identity = &agentv1.IdentityBinding{TenantId: s.cfg.TenantID}
	p.SignatureMetadata = &agentv1.SignatureMetadata{ProfileVersion: capsdk.ProductionProfileVersion, Algorithm: capsdk.ProductionAlgorithm,
		MessageId: id, Audience: subject, KeyId: keyID, ExpiresAt: timestamppb.New(time.Now().Add(2 * time.Minute))}
	return capsdk.SignProductionPacket(p, key)
}

// publish signs as client or scheduler according to the harness-owned subject.
func (s *shim) publish(subject string, p *agentv1.BusPacket) ([]byte, error) {
	raw, err := s.seal(subject, p)
	if err != nil {
		return nil, fmt.Errorf("sign: %w", err)
	}
	if err := s.nc.Publish(subject, raw); err != nil {
		return nil, fmt.Errorf("publish %s: %w", subject, err)
	}
	return raw, nil
}
