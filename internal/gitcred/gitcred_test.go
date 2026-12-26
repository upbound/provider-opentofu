/*
SPDX-FileCopyrightText: 2026 Upbound Inc. <https://upbound.io>

SPDX-License-Identifier: Apache-2.0
*/

package gitcred

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/pkg/errors"
)

func TestWithDirConcurrent(t *testing.T) {
	t.Setenv(EnvVar, "")
	os.Unsetenv(EnvVar)

	const callers, rounds = 8, 50
	var wg sync.WaitGroup
	errs := make(chan error, callers*rounds)
	for i := range callers {
		// Even callers have git credentials, odd ones have none.
		dir := ""
		if i%2 == 0 {
			dir = fmt.Sprintf("/tmp/tofu/caller-%d", i)
		}
		wg.Go(func() {
			for range rounds {
				err := WithDir(dir, func() error {
					runtime.Gosched()
					got, set := os.LookupEnv(EnvVar)
					if dir == "" && set {
						return errors.Errorf("caller without credentials saw %s=%q", EnvVar, got)
					}
					if got != dir {
						return errors.Errorf("caller with %q saw %q", dir, got)
					}
					return nil
				})
				if err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got, set := os.LookupEnv(EnvVar); set {
		t.Errorf("%s still set after WithDir returned: %q", EnvVar, got)
	}
}

func TestWithDirReturnsError(t *testing.T) {
	want := errors.New("pull failed")
	if got := WithDir("/tmp/tofu/x", func() error { return want }); !errors.Is(got, want) {
		t.Errorf("WithDir(...): want %v, got %v", want, got)
	}
	if got, set := os.LookupEnv(EnvVar); set {
		t.Errorf("%s still set after a failed fn: %q", EnvVar, got)
	}
}

func TestEnv(t *testing.T) {
	cases := map[string]string{
		"":            "GIT_CRED_DIR=",
		"/tmp/tofu/a": "GIT_CRED_DIR=/tmp/tofu/a",
	}
	for dir, want := range cases {
		if got := Env(dir); got != want {
			t.Errorf("Env(%q): want %q, got %q", dir, want, got)
		}
	}
}
