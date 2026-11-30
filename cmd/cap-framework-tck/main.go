// Copyright (c) 2026 The cordum Agent Protocol Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
)

func main() {
	// The hidden __shim mode is the adapter-v1 process cap-tck launches; see shim.go.
	if len(os.Args) > 1 && os.Args[1] == "__shim" {
		os.Exit(runShim(os.Args[2:], os.Stdin, os.Stdout))
	}
	fmt.Fprintln(os.Stderr, "Usage: cap-framework-tck run (not yet available)")
	os.Exit(2)
}
