// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	agentv1 "github.com/cordum-io/cap/v2/cordum/agent/v1"
	"github.com/cordum-io/cap/v2/internal/referencescheduler"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// driveInjected never expects a scheduler terminal for the injected job.
func (s *shim) driveInjected(ctx context.Context, id string, params map[string]string) (*observed, string, error) {
	w, err := s.watch()
	if err != nil {
		return nil, "", err
	}
	defer w.close()
	r, err := s.request(ctx, "tck-succeed", []byte("{}"))
	if err != nil {
		return nil, "", err
	}
	o := w.job(r.JobId)
	if strings.HasPrefix(id, "lifecycle/") || strings.HasPrefix(id, "malformed/") {
		r.Dispatch = &agentv1.DispatchIdentity{DispatchId: "dsp-1", Attempt: 1, AssignedWorkerId: s.cfg.WorkerID}
	} else if r.Dispatch, err = s.dispatch(params); err != nil {
		return o, "", err
	}
	var why string
	switch {
	case strings.HasPrefix(id, "lifecycle/"), strings.HasPrefix(id, "duplicates/"):
		why, err = s.duplicates(ctx, w, r, strings.HasPrefix(id, "lifecycle/"), params)
	case strings.HasPrefix(id, "retries/"):
		why, err = s.retries(ctx, w, r, params)
	case strings.HasPrefix(id, "malformed/"):
		why, err = s.malformed(ctx, w, r, strings.TrimPrefix(id, "malformed/"))
	default:
		err = errors.New("injected case not implemented")
	}
	return o, why, err
}

func (s *shim) duplicates(ctx context.Context, w *watch, r *agentv1.JobRequest, terminalGuard bool, params map[string]string) (string, error) {
	deliveries := 2
	if !terminalGuard {
		var err error
		if deliveries, err = strconv.Atoi(params["deliveries"]); err != nil || deliveries < 1 {
			return "", errors.New("invalid deliveries")
		}
	}
	o := w.job(r.JobId)
	if _, err := s.inject(r); err != nil {
		return "", err
	}
	if err := w.until(ctx, "first injected result", func() bool { return len(o.results) > 0 }); err != nil {
		return "", err
	}
	for i := 1; i < deliveries; i++ {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("%w during redelivery", errCaseTimeout)
		}
		if _, err := s.inject(r); err != nil { // same request, fresh signed message id
			return "", err
		}
	}
	if terminalGuard {
		if err := s.cancelInjected(r); err != nil {
			return "", err
		}
	}
	if _, err := s.barrier(ctx, w); err != nil {
		return "", err
	}
	return judgeDuplicates(o, terminalGuard, deliveries, params["expect"]), nil
}

func judgeDuplicates(o *observed, terminalGuard bool, deliveries int, expect string) string {
	if !slices.Equal(o.progress, []string{invoked}) || o.results[0].GetStatus() != agentv1.JobStatus_JOB_STATUS_SUCCEEDED {
		return "expected one invocation and a successful result"
	}
	if !terminalGuard && expect != "one-side-effect" && len(o.results) != deliveries {
		return fmt.Sprintf("want %d results, got %d", deliveries, len(o.results))
	}
	for _, result := range o.results {
		if !proto.Equal(result, o.results[0]) {
			return "result differs from the recorded success"
		}
	}
	return ""
}

func (s *shim) retries(ctx context.Context, w *watch, r *agentv1.JobRequest, params map[string]string) (string, error) {
	active, err := strconv.ParseUint(params["activeAttempt"], 10, 64)
	if err != nil || active == 0 {
		return "", errors.New("invalid activeAttempt")
	}
	hold := proto.Clone(r).(*agentv1.JobRequest)
	hold.Dispatch.Attempt, hold.Dispatch.AssignedWorkerId = active, s.cfg.WorkerID
	hold.Meta.Capability, hold.Budget = "tck-wait-for-cancel", &agentv1.Budget{DeadlineMs: 5000}
	o := w.job(r.JobId)
	if _, err := s.inject(hold); err != nil {
		return "", err
	}
	if err := w.until(ctx, "active invocation", func() bool { return slices.Contains(o.progress, invoked) }); err != nil {
		return "", err
	}
	// Nothing else is queued on the direct subject. Do not release the held
	// attempt with a cleanup cancel: that can overtake this dispatch.
	switch params["event"] {
	case "dispatch":
		_, err = s.inject(r)
	case "cancel":
		err = s.cancelInjected(r)
	default:
		err = errors.New("invalid retry event")
	}
	if err != nil {
		return "", err
	}
	var ended *agentv1.JobResult
	if err := w.until(ctx, "active attempt result", func() bool {
		for _, result := range o.results {
			if result.GetDispatch().GetAttempt() == active {
				ended = result
				return true
			}
		}
		return false
	}); err != nil {
		return "", err
	}
	if _, err := s.barrier(ctx, w); err != nil {
		return "", err
	}
	return judgeRetry(o, ended, r.Dispatch.Attempt, params), nil
}

func judgeRetry(o *observed, active *agentv1.JobResult, attempt uint64, params map[string]string) string {
	if params["event"] == "cancel" {
		if params["expect"] == "cancel" && active.GetStatus() == agentv1.JobStatus_JOB_STATUS_CANCELLED {
			return ""
		}
		if params["expect"] == "reject" && active.GetStatus() == agentv1.JobStatus_JOB_STATUS_FAILED &&
			active.GetErrorCodeEnum() == agentv1.ErrorCode_ERROR_CODE_JOB_TIMEOUT {
			return ""
		}
		return "cancel outcome did not match the active attempt"
	}
	markers, invocations, results := 0, 0, 0
	for i, a := range o.attempts {
		if a == attempt {
			markers++
			if o.progress[i] == invoked {
				invocations++
			}
		}
	}
	for _, result := range o.results {
		if result.GetDispatch().GetAttempt() == attempt {
			results++
		}
	}
	if params["expect"] == "invoke" && invocations == 1 || params["expect"] == "reject" && markers == 0 && results == 0 {
		return ""
	}
	return fmt.Sprintf("attempt %d: %d invocations, %d progress, %d results", attempt, invocations, markers, results)
}

func (s *shim) malformed(ctx context.Context, w *watch, r *agentv1.JobRequest, mutation string) (string, error) {
	p := &agentv1.BusPacket{Payload: &agentv1.BusPacket_JobRequest{JobRequest: r}}
	switch mutation {
	case "empty-envelope":
		p.Payload = nil
	case "oversize-string":
		r.Dispatch.DispatchId = strings.Repeat("x", 129)
	case "oversize-map":
		r.Labels = map[string]string{}
		for i := 0; i < 1001; i++ {
			r.Labels[strconv.Itoa(i)] = "x"
		}
	case "oversize-repeated":
		for i := 0; i < 1001; i++ {
			r.Meta.RiskTags = append(r.Meta.RiskTags, "x")
		}
	}
	subject := referencescheduler.WorkerSubject(s.cfg.WorkerID)
	raw, err := s.seal(subject, p) // never publish the unmutated valid request
	if err == nil {
		raw, err = malformedWire(raw, mutation)
	}
	if err == nil {
		err = s.nc.Publish(subject, raw)
	}
	if err != nil {
		return "", err
	}
	barrier, err := s.barrier(ctx, w)
	if err != nil {
		return "", err
	}
	for id, o := range w.jobs {
		if id != barrier && (len(o.progress) != 0 || len(o.results) != 0 || o.terminal != nil) {
			return "verified traffic after malformed delivery", nil
		}
	}
	return "", nil
}

func malformedWire(raw []byte, mutation string) ([]byte, error) {
	switch mutation {
	case "truncated-wire":
		return raw[:len(raw)/2], nil
	case "overlong-wire":
		return append(raw, make([]byte, (1<<20)+1-len(raw))...), nil
	case "duplicate-oneof":
		return protowire.AppendBytes(protowire.AppendTag(raw, 16, protowire.BytesType), nil), nil
	case "non-minimal-encoding", "unsupported-protocol-version", "unknown-payload":
		for offset := 0; offset < len(raw); {
			number, kind, size := protowire.ConsumeField(raw[offset:])
			if size < 0 {
				return nil, protowire.ParseError(size)
			}
			var replacement []byte
			if number == 4 && mutation == "non-minimal-encoding" {
				replacement = []byte{0x20, 0x81, 0x00}
			} else if number == 4 && mutation == "unsupported-protocol-version" {
				replacement = []byte{0x20, 0x02}
			} else if number == 10 && mutation == "unknown-payload" {
				_, _, tagSize := protowire.ConsumeTag(raw[offset:])
				replacement = append(protowire.AppendTag(nil, 99, kind), raw[offset+tagSize:offset+size]...)
			}
			if replacement != nil {
				out := append(append([]byte(nil), raw[:offset]...), replacement...)
				return append(out, raw[offset+size:]...), nil
			}
			offset += size
		}
		return nil, errors.New("mutation field missing")
	default:
		return raw, nil // semantic mutations were signed above
	}
}
