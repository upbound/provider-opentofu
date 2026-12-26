/*
SPDX-FileCopyrightText: 2026 Upbound Inc. <https://upbound.io>

SPDX-License-Identifier: Apache-2.0
*/

// Package gitcred scopes GIT_CRED_DIR, which the git credential helper in the
// provider image reads, to the Workspace that needs it. The variable belongs
// to the provider process, which both the cluster and the namespaced
// Workspace controllers share.
package gitcred

import (
	"os"
	"sync"

	"github.com/pkg/errors"
)

// EnvVar is read by the credential helper in the image's /.gitconfig.
const EnvVar = "GIT_CRED_DIR"

// mu is shared by every caller in the process, whichever controller it
// belongs to.
var mu sync.Mutex

// WithDir runs fn with GIT_CRED_DIR set to dir, or unset when dir is empty,
// and unsets it before returning. Callers are serialised so that fn never
// sees the directory of another caller. Keep fn to the work that reads the
// process environment, such as a go-getter pull.
func WithDir(dir string, fn func() error) error {
	mu.Lock()
	defer mu.Unlock()
	if err := set(dir); err != nil {
		return errors.Wrap(err, "cannot set "+EnvVar)
	}
	defer os.Unsetenv(EnvVar) //nolint:errcheck // Unsetenv only fails for an invalid name.
	return fn()
}

// Env returns GIT_CRED_DIR=dir for a child process environment. It is empty
// when dir is empty, so a child never inherits a value set by another caller.
func Env(dir string) string {
	return EnvVar + "=" + dir
}

func set(dir string) error {
	if dir == "" {
		return os.Unsetenv(EnvVar)
	}
	return os.Setenv(EnvVar, dir)
}
