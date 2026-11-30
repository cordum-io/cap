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
	if !slices.Equal(o.progress, []string{invoked}) || o.results[0].GetStatus() != agentv1.JobStatus_JOB_STATUS_SUCCEEDED {
		return "expected one invocation and a successful result", nil
	}
	if !terminalGuard && params["expect"] != "one-side-effect" && len(o.results) != deliveries {
		return fmt.Sprintf("want %d results, got %d", deliveries, len(o.results)), nil
	}
	for _, result := range o.results {
		if !proto.Equal(result, o.results[0]) {
			return "result differs from the recorded success", nil
		}
	}
	return "", nil
}
