/*
SPDX-FileCopyrightText: 2025 Upbound Inc. <https://upbound.io>

SPDX-License-Identifier: Apache-2.0
*/

package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/google/go-cmp/cmp"
	"github.com/pkg/errors"
	"github.com/spf13/afero"
	corev1 "k8s.io/api/core/v1"
	extensionsV1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"

	"github.com/upbound/provider-opentofu/apis/namespaced"
	"github.com/upbound/provider-opentofu/apis/namespaced/v1beta1"
	"github.com/upbound/provider-opentofu/internal/clients"
	"github.com/upbound/provider-opentofu/internal/gitcred"
	"github.com/upbound/provider-opentofu/internal/opentofu"
)

const (
	tfChecksum              = "checksum"
	errProviderConfigNotSet = "provider config is not set"
)

type ErrFs struct {
	afero.Fs

	errs map[string]error
}

func (e *ErrFs) MkdirAll(path string, perm os.FileMode) error {
	if err := e.errs[path]; err != nil {
		return err
	}
	return e.Fs.MkdirAll(path, perm)
}

// Called by afero.WriteFile
func (e *ErrFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if err := e.errs[name]; err != nil {
		return nil, err
	}
	return e.Fs.OpenFile(name, flag, perm)
}

type MockTofu struct {
	MockInit                   func(ctx context.Context, o ...opentofu.InitOption) error
	MockWorkspace              func(ctx context.Context, name string) error
	MockOutputs                func(ctx context.Context) ([]opentofu.Output, error)
	MockResources              func(ctx context.Context) ([]string, error)
	MockDiff                   func(ctx context.Context, o ...opentofu.Option) (bool, error)
	MockApply                  func(ctx context.Context, o ...opentofu.Option) error
	MockDestroy                func(ctx context.Context, o ...opentofu.Option) error
	MockDeleteCurrentWorkspace func(ctx context.Context) error
	MockGenerateChecksum       func(ctx context.Context) (string, error)
}

func (tf *MockTofu) Init(ctx context.Context, o ...opentofu.InitOption) error {
	return tf.MockInit(ctx, o...)
}

func (tf *MockTofu) GenerateChecksum(ctx context.Context) (string, error) {
	return tf.MockGenerateChecksum(ctx)
}

func (tf *MockTofu) Workspace(ctx context.Context, name string) error {
	return tf.MockWorkspace(ctx, name)
}

func (tf *MockTofu) Outputs(ctx context.Context) ([]opentofu.Output, error) {
	return tf.MockOutputs(ctx)
}

func (tf *MockTofu) Resources(ctx context.Context) ([]string, error) {
	return tf.MockResources(ctx)
}

func (tf *MockTofu) Diff(ctx context.Context, o ...opentofu.Option) (bool, error) {
	return tf.MockDiff(ctx, o...)
}

func (tf *MockTofu) Apply(ctx context.Context, o ...opentofu.Option) error {
	return tf.MockApply(ctx, o...)
}

func (tf *MockTofu) Destroy(ctx context.Context, o ...opentofu.Option) error {
	return tf.MockDestroy(ctx, o...)
}

func (tf *MockTofu) DeleteCurrentWorkspace(ctx context.Context) error {
	return tf.MockDeleteCurrentWorkspace(ctx)
}

func TestConnect(t *testing.T) {
	errBoom := errors.New("boom")
	errNoProviderConfig := errors.New(errProviderConfigNotSet)
	uid := types.UID("no-you-id")
	tfCreds := "credentials"

	type fields struct {
		kube  client.Client
		usage clients.ModernTracker
		fs    afero.Afero
		tofu  func(dir string, usePluginCache bool, enableTofuCLILogging bool, logger logging.Logger, envs ...string) tofuclient
	}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   error
	}{
		"NotWorkSpaceError": {
			reason: "We should return an error if the supplied managed resource is not a Workspace",
			fields: fields{},
			args: args{
				mg: nil,
			},
			want: errors.New(errNotWorkspace),
		},
		"MakeDirError": {
			reason: "We should return any error encountered while making a directory for our configuration",
			fields: fields{
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join(tfDir, string(uid)): errBoom},
					},
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
				},
			},
			want: errors.Wrap(errBoom, errMkdir),
		},
		"TrackUsageError": {
			reason: "We should return any error encountered while tracking ProviderConfig usage",
			fields: fields{
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return errBoom }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
				},
			},
			want: errors.Wrap(errNoProviderConfig, "failed to resolve provider config"),
		},
		"GetProviderConfigError": {
			reason: "We should return any error encountered while getting our ProviderConfig",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(errNoProviderConfig),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
				},
			},
			want: errors.Wrap(errors.Wrap(errNoProviderConfig, "cannot get provider config"), "failed to resolve provider config"),
		},
		"GetProviderConfigCredentialsError": {
			reason: "We should return any error encountered while getting our ProviderConfig credentials",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							// We're testing through CommonCredentialsExtractor
							// here. We cause an error to be returned by asking
							// for credentials from the environment, but not
							// specifying an environment variable.
							pc.Spec.Credentials = []v1beta1.ProviderCredentials{{
								Source: xpv2.CredentialsSourceEnvironment,
							}}
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
				},
			},
			want: errors.Wrap(errors.New("cannot extract from environment variable when none specified"), errGetCreds),
		},
		"WriteProviderConfigCredentialsError": {
			reason: "We should return any error encountered while writing our ProviderConfig credentials to a file",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							pc.Spec.Credentials = []v1beta1.ProviderCredentials{{
								Filename: tfCreds,
								Source:   xpv2.CredentialsSourceNone,
							}}
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join(tfDir, string(uid), tfCreds): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit:      func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
						MockWorkspace: func(ctx context.Context, name string) error { return errors.New(errWriteCreds) },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWriteCreds),
		},
		"WriteProviderConfigCredentialsEntrypointError": {
			reason: "We should return any error encountered while writing our ProviderConfig credentials to a file with entrypoint subdir",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							pc.Spec.Credentials = []v1beta1.ProviderCredentials{{
								Filename: tfCreds,
								Source:   xpv2.CredentialsSourceNone,
							}}
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join(tfDir, string(uid), "subdir", tfCreds): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module:     "I'm HCL!",
							Source:     v1beta1.ModuleSourceInline,
							Entrypoint: "subdir",
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWriteCreds),
		},
		"EntrypointOutsideWorkspace": {
			reason: "We should reject an entrypoint that resolves outside the workspace directory before writing anything there",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							pc.Spec.Credentials = []v1beta1.ProviderCredentials{{
								Filename: tfCreds,
								Source:   xpv2.CredentialsSourceNone,
							}}
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join(tfDir, string(uid), "subdir", tfCreds): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module:     "I'm HCL!",
							Source:     v1beta1.ModuleSourceInline,
							Entrypoint: "../other-workspace",
						},
					},
				},
			},
			want: errors.New(errEntrypoint),
		},
		"WriteProviderGitCredentialsError": {
			reason: "We should return any error encountered while writing our git credentials to a file",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							pc.Spec.Credentials = []v1beta1.ProviderCredentials{{
								Filename: ".git-credentials",
								Source:   xpv2.CredentialsSourceNone,
							}}
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join("/tmp", tfDir, string(uid), ".git-credentials"): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module: "github.com/crossplane/rocks",
							Source: v1beta1.ModuleSourceRemote,
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWriteGitCreds),
		},
		"WriteProviderGitCredentialsMkdirError": {
			reason: "We should return any error encountered while creating the credentials directory in /tmp",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							pc.Spec.Credentials = []v1beta1.ProviderCredentials{{
								Filename: ".git-credentials",
								Source:   xpv2.CredentialsSourceNone,
							}}
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join("/tmp", tfDir, string(uid)): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module: "github.com/crossplane/rocks",
							Source: v1beta1.ModuleSourceRemote,
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWriteGitCreds),
		},
		"WriteConfigError": {
			reason: "We should return any error encountered while writing our crossplane-provider-config.tf file",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							cfg := "I'm HCL!"
							pc.Spec.Configuration = &cfg
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join(tfDir, string(uid), tfConfig): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module: "I'm HCL!",
							Source: v1beta1.ModuleSourceInline,
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWriteConfig),
		},
		"WriteConfigEntrypointError": {
			reason: "We should return any error encountered while writing our crossplane-provider-config.tf file to entrypoint subdir location",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							cfg := "I'm HCL!"
							pc.Spec.Configuration = &cfg
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join(tfDir, string(uid), "subdir", tfConfig): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module:     "I'm HCL!",
							Source:     v1beta1.ModuleSourceInline,
							Entrypoint: "subdir",
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWriteConfig),
		},
		"WriteMainError": {
			reason: "We should return any error encountered while writing our main.tf file",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join(tfDir, string(uid), tfMain): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module: "I'm HCL!",
							Source: v1beta1.ModuleSourceInline,
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWriteMain+tfMain),
		},
		"WriteMainJsonError": {
			reason: "We should return any error encountered while writing our main.tf file",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: afero.Afero{
					Fs: &ErrFs{
						Fs:   afero.NewMemMapFs(),
						errs: map[string]error{filepath.Join(tfDir, string(uid), tfMainJSON): errBoom},
					},
				},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module:       "I'm JSON!",
							Source:       v1beta1.ModuleSourceInline,
							InlineFormat: v1beta1.FileFormatJSON,
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWriteMain+tfMainJSON),
		},
		"TofuInitError": {
			reason: "We should return any error encountered while initializing Tofu",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{MockInit: func(_ context.Context, _ ...opentofu.InitOption) error { return errBoom }}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errInit),
		},
		"TofuWorkspaceError": {
			reason: "We should return any error encountered while selecting a tofu workspace",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit:      func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
						MockWorkspace: func(_ context.Context, _ string) error { return errBoom },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errWorkspace),
		},
		"GenerateChecksumError": {
			reason: "We should return any error when generating the workspace checksum",
			fields: fields{kube: &test.MockClient{
				MockGet: test.NewMockGetFn(nil),
				MockScheme: func() *runtime.Scheme {
					s := runtime.NewScheme()
					if err := namespaced.AddToScheme(s); err != nil {
						t.Fatal(err)
					}
					return s
				},
			},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return "", errBoom },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module: "I'm HCL!",
							Source: v1beta1.ModuleSourceInline,
						},
					},
					Status: v1beta1.WorkspaceStatus{
						AtProvider: v1beta1.WorkspaceObservation{
							Checksum: tfChecksum,
						},
					},
				},
			},
			want: errors.Wrap(errBoom, errChecksum),
		},
		"ChecksumMatches": {
			reason: "We should return any error when generating the workspace checksum",
			fields: fields{kube: &test.MockClient{
				MockGet: test.NewMockGetFn(nil),
				MockScheme: func() *runtime.Scheme {
					s := runtime.NewScheme()
					if err := namespaced.AddToScheme(s); err != nil {
						t.Fatal(err)
					}
					return s
				},
			},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
						MockWorkspace:        func(_ context.Context, _ string) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
						ForProvider: v1beta1.WorkspaceParameters{
							Module: "I'm HCL!",
							Source: v1beta1.ModuleSourceInline,
						},
					},
					Status: v1beta1.WorkspaceStatus{
						AtProvider: v1beta1.WorkspaceObservation{
							Checksum: tfChecksum,
						},
					},
				},
			},
			want: nil,
		},
		"Success": {
			reason: "We should not return an error when we successfully 'connect' to tofu",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit:             func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
						MockWorkspace:        func(_ context.Context, _ string) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							InitArgs: []string{"-upgrade=true"},
						},
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
				},
			},
			want: nil,
		},
		"RemotePullPolicyIfNotPresentSkipsDownload": {
			reason: "Remote module with IfNotPresent policy should skip download when .terraform.lock.hcl exists and URL unchanged",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: func() afero.Afero {
					fs := afero.Afero{Fs: afero.NewMemMapFs()}
					lockFileContent := `# This file is maintained automatically by "tofu init".
provider "registry.opentofu.org/hashicorp/aws" {
  version = "5.0.0"
}
`
					fs.WriteFile(filepath.Join(tfDir, string(uid), ".terraform.lock.hcl"), []byte(lockFileContent), 0644)
					return fs
				}(),
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit:             func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
						MockWorkspace:        func(_ context.Context, _ string) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							Source:           v1beta1.ModuleSourceRemote,
							Module:           "git::https://github.com/org/repo?ref=v1.0.0",
							RemotePullPolicy: func() *v1beta1.RemotePullPolicy { p := v1beta1.RemotePullPolicyIfNotPresent; return &p }(),
						},
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
					Status: v1beta1.WorkspaceStatus{
						AtProvider: v1beta1.WorkspaceObservation{
							RemoteSource: "git::https://github.com/org/repo?ref=v1.0.0",
						},
					},
				},
			},
			want: nil,
		},
		"RemotePullPolicyIfNotPresentSkipsDownloadWithEntrypoint": {
			reason: "Remote module with IfNotPresent policy should skip download when .terraform.lock.hcl exists in entrypoint subdirectory",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: func() afero.Afero {
					fs := afero.Afero{Fs: afero.NewMemMapFs()}
					lockFileContent := `# This file is maintained automatically by "tofu init".
provider "registry.opentofu.org/hashicorp/aws" {
  version = "5.0.0"
}
`
					fs.WriteFile(filepath.Join(tfDir, string(uid), "examples/aws", ".terraform.lock.hcl"), []byte(lockFileContent), 0644)
					return fs
				}(),
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit:             func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
						MockWorkspace:        func(_ context.Context, _ string) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							Source:           v1beta1.ModuleSourceRemote,
							Module:           "git::https://github.com/org/repo?ref=v1.0.0",
							Entrypoint:       "examples/aws",
							RemotePullPolicy: func() *v1beta1.RemotePullPolicy { p := v1beta1.RemotePullPolicyIfNotPresent; return &p }(),
						},
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
					Status: v1beta1.WorkspaceStatus{
						AtProvider: v1beta1.WorkspaceObservation{
							RemoteSource: "git::https://github.com/org/repo?ref=v1.0.0",
						},
					},
				},
			},
			want: nil,
		},
		"RemotePullPolicyIfNotPresentAttemptsDownloadWithEntrypointWrongLocation": {
			reason: "Remote module with IfNotPresent and entrypoint should attempt download when .terraform.lock.hcl is in base dir (not entrypoint)",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: func() afero.Afero {
					fs := afero.Afero{Fs: afero.NewMemMapFs()}
					// Create .terraform.lock.hcl in the WRONG location (base dir instead of entrypoint subdir)
					lockFileContent := `# This file is maintained automatically by "tofu init".
provider "registry.opentofu.org/hashicorp/aws" {
  version = "5.0.0"
}
`
					fs.WriteFile(filepath.Join(tfDir, string(uid), ".terraform.lock.hcl"), []byte(lockFileContent), 0644)
					return fs
				}(),
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit:             func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
						MockWorkspace:        func(_ context.Context, _ string) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							Source:           v1beta1.ModuleSourceRemote,
							Module:           "git::https://github.com/org/repo?ref=v1.0.0",
							Entrypoint:       "examples/aws",
							RemotePullPolicy: func() *v1beta1.RemotePullPolicy { p := v1beta1.RemotePullPolicyIfNotPresent; return &p }(),
						},
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
					Status: v1beta1.WorkspaceStatus{
						AtProvider: v1beta1.WorkspaceObservation{
							RemoteSource: "git::https://github.com/org/repo?ref=v1.0.0",
						},
					},
				},
			},
			want: nil, // Handled by special case logic
		},
		"RemotePullPolicyIfNotPresentAttemptsDownloadWhenURLChanged": {
			reason: "Remote module with IfNotPresent policy should attempt download when URL changes",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs: func() afero.Afero {
					fs := afero.Afero{Fs: afero.NewMemMapFs()}
					lockFileContent := `# This file is maintained automatically by "tofu init".
provider "registry.opentofu.org/hashicorp/aws" {
  version = "5.0.0"
}
`
					fs.WriteFile(filepath.Join(tfDir, string(uid), ".terraform.lock.hcl"), []byte(lockFileContent), 0644)
					return fs
				}(),
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit:             func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
						MockWorkspace:        func(_ context.Context, _ string) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							Source:           v1beta1.ModuleSourceRemote,
							Module:           "git::https://github.com/org/repo?ref=v2.0.0",
							RemotePullPolicy: func() *v1beta1.RemotePullPolicy { p := v1beta1.RemotePullPolicyIfNotPresent; return &p }(),
						},
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
					Status: v1beta1.WorkspaceStatus{
						AtProvider: v1beta1.WorkspaceObservation{
							RemoteSource: "git::https://github.com/org/repo?ref=v1.0.0",
						},
					},
				},
			},
			want: nil,
		},
		"RemotePullPolicyIfNotPresentAttemptsDownloadWhenNotPresent": {
			reason: "Remote module with IfNotPresent policy should attempt download when .terraform.lock.hcl missing",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit:             func(ctx context.Context, o ...opentofu.InitOption) error { return nil },
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
						MockWorkspace:        func(_ context.Context, _ string) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							Source:           v1beta1.ModuleSourceRemote,
							Module:           "git::https://github.com/org/repo?ref=v1.0.0",
							RemotePullPolicy: func() *v1beta1.RemotePullPolicy { p := v1beta1.RemotePullPolicyIfNotPresent; return &p }(),
						},
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
				},
			},
			want: nil,
		},
		"SuccessUsingBackendFile": {
			reason: "We should not return an error when we successfully 'connect' to tofu using a Backend file",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok {
							cfg := "I'm HCL!"
							backendFile := "I'm a backend!"
							pc.Spec.Configuration = &cfg
							pc.Spec.BackendFile = &backendFile
						}
						return nil
					}),
					MockScheme: func() *runtime.Scheme {
						s := runtime.NewScheme()
						if err := namespaced.AddToScheme(s); err != nil {
							t.Fatal(err)
						}
						return s
					},
				},
				usage: clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
				fs:    afero.Afero{Fs: afero.NewMemMapFs()},
				tofu: func(_ string, _ bool, _ bool, _ logging.Logger, _ ...string) tofuclient {
					return &MockTofu{
						MockInit: func(ctx context.Context, o ...opentofu.InitOption) error {
							args := opentofu.InitArgsToString(o)
							if len(args) != 2 {
								return errors.New("two init args are expected")
							} else if args[0] != "-backend-config=/tofu/no-you-id/crossplane.remote.tfbackend" {
								return errors.Errorf("backend config arg has invalid value: %s", args[0])
							}
							return nil
						},
						MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
						MockWorkspace:        func(_ context.Context, _ string) error { return nil },
					}
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{UID: uid},
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							InitArgs: []string{"-upgrade=true"},
						},
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							ProviderConfigReference: &xpv2.ProviderConfigReference{
								Kind: "ClusterProviderConfig",
							},
						},
					},
				},
			},
			want: nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := connector{
				kube:   tc.fields.kube,
				usage:  tc.fields.usage,
				fs:     tc.fields.fs,
				tofu:   tc.fields.tofu,
				logger: logging.NewNopLogger(),
			}
			_, err := c.Connect(tc.args.ctx, tc.args.mg)

			// Special handling for RemotePullPolicy download attempt tests
			if strings.Contains(name, "AttemptsDownload") {
				if err == nil {
					t.Errorf("\n%s\ne.Connect(...): expected error (download attempt), got nil\n", tc.reason)
				} else if !strings.Contains(err.Error(), errRemoteModule) {
					t.Errorf("\n%s\ne.Connect(...): expected error containing %q, got: %v\n", tc.reason, errRemoteModule, err)
				}
			} else {
				if diff := cmp.Diff(tc.want, err, test.EquateErrors()); diff != "" {
					t.Errorf("\n%s\ne.Connect(...): -want error, +got error:\n%s\n", tc.reason, diff)
				}
			}
		})
	}
}

// connSecretGetFn returns the connection secret with the supplied data for the
// supplied key, and NotFound for any other object.
func connSecretGetFn(key client.ObjectKey, data map[string][]byte) test.MockGetFn {
	return func(_ context.Context, k client.ObjectKey, obj client.Object) error {
		s, ok := obj.(*corev1.Secret)
		if !ok || k != key {
			return kerrors.NewNotFound(corev1.Resource("secrets"), k.Name)
		}
		s.Data = data
		return nil
	}
}

func TestObserve(t *testing.T) {
	errBoom := errors.New("boom")
	now := metav1.Now()
	connSecretKey := client.ObjectKey{Namespace: "default", Name: "conn"}
	connSecretWorkspace := func() *v1beta1.Workspace {
		return &v1beta1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Namespace: connSecretKey.Namespace},
			Spec: v1beta1.WorkspaceSpec{
				ManagedResourceSpec: xpv2.ManagedResourceSpec{
					WriteConnectionSecretToReference: &xpv2.LocalSecretReference{Name: connSecretKey.Name},
				},
			},
		}
	}
	stringOutput := func(ctx context.Context) ([]opentofu.Output, error) {
		return []opentofu.Output{{Name: "string", Type: opentofu.OutputTypeString}}, nil
	}
	type fields struct {
		tofu tofuclient
		kube client.Client
	}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	type want struct {
		o   managed.ExternalObservation
		wo  v1beta1.WorkspaceObservation
		err error
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   want
	}{
		"NotAWorkspaceError": {
			reason: "We should return an error if the supplied managed resource is not a Workspace",
			args: args{
				mg: nil,
			},
			want: want{
				err: errors.New(errNotWorkspace),
			},
		},
		"GetConfigMapError": {
			reason: "We should return any error we encounter getting tfvars from a ConfigMap",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.ConfigMap); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarFiles: []v1beta1.VarFile{
								{
									Source:                v1beta1.VarFileSourceConfigMapKey,
									ConfigMapKeyReference: &v1beta1.KeyReference{},
								},
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrap(errors.Wrap(errBoom, errVarFile), errOptions),
			},
		},
		"GetSecretError": {
			reason: "We should return any error we encounter getting tfvars from a Secret",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.Secret); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarFiles: []v1beta1.VarFile{
								{
									Source:             v1beta1.VarFileSourceSecretKey,
									SecretKeyReference: &v1beta1.KeyReference{},
								},
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrap(errors.Wrap(errBoom, errVarFile), errOptions),
			},
		},
		"GetVarMapError": {
			reason: "We should return any error we encounter getting tfvars from varmap",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.Secret); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarMap: &runtime.RawExtension{
								Raw: []byte("I'm not JSON"),
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrap(errors.Wrap(errors.New("json: error calling MarshalJSON for type *runtime.RawExtension: cannot convert RawExtension with unrecognized content type to unstructured"), errVarMap), errOptions),
			},
		},
		"DiffError": {
			reason: "We should return any error encountered while diffing the tofu configuration",
			fields: fields{
				tofu: &MockTofu{
					MockDiff: func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, errBoom },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{},
			},
			want: want{
				err: errors.Wrap(errBoom, errDiff),
			},
		},
		"DiffErrorDeletedWithExistingResources": {
			reason: "We should return ResourceUpToDate true when resource is deleted and there are existing resources but tofu plan fails",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, errBoom },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockOutputs:          func(ctx context.Context) ([]opentofu.Output, error) { return nil, nil },
					MockResources: func(ctx context.Context) ([]string, error) {
						return []string{"cool_resource.very"}, nil
					},
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{
						DeletionTimestamp: &now,
					},
				},
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:    true,
					ResourceUpToDate:  true,
					ConnectionDetails: managed.ConnectionDetails{},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs:  map[string]extensionsV1.JSON{},
				},
			},
		},
		"DiffErrorDeletedWithoutExistingResources": {
			reason: "We should return ResourceUpToDate true when resource is deleted and there are no existing resources and tofu plan fails",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:                   func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, errBoom },
					MockGenerateChecksum:       func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockOutputs:                func(ctx context.Context) ([]opentofu.Output, error) { return nil, nil },
					MockResources:              func(ctx context.Context) ([]string, error) { return nil, nil },
					MockDeleteCurrentWorkspace: func(ctx context.Context) error { return nil },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{
						DeletionTimestamp: &now,
					},
				},
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:    false,
					ResourceUpToDate:  true,
					ConnectionDetails: managed.ConnectionDetails{},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs:  map[string]extensionsV1.JSON{},
				},
			},
		},
		"DiffErrorDeletedWithoutExistingResourcesWorkspaceDeleteError": {
			reason: "We should return ResourceUpToDate true when resource is deleted and there are no existing resources and tofu plan fails",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:                   func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, errBoom },
					MockResources:              func(ctx context.Context) ([]string, error) { return nil, nil },
					MockDeleteCurrentWorkspace: func(ctx context.Context) error { return errBoom },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{
						DeletionTimestamp: &now,
					},
				},
			},
			want: want{
				err: errors.Wrap(errBoom, errDeleteWorkspace),
			},
		},
		"ResourcesError": {
			reason: "We should return any error encountered while listing extant tofu resources",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:      func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockResources: func(ctx context.Context) ([]string, error) { return nil, errBoom },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{},
			},
			want: want{
				err: errors.Wrap(errBoom, errResources),
			},
		},
		"OutputsError": {
			reason: "We should return any error encountered while listing tofu outputs",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:      func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockResources: func(ctx context.Context) ([]string, error) { return nil, nil },
					MockOutputs:   func(ctx context.Context) ([]opentofu.Output, error) { return nil, errBoom },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{},
			},
			want: want{
				err: errors.Wrap(errBoom, errOutputs),
			},
		},
		"WorkspaceDoesNotExist": {
			reason: "A workspace with zero resources should be considered to be non-existent",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources:        func(ctx context.Context) ([]string, error) { return []string{}, nil },
					MockOutputs:          func(ctx context.Context) ([]opentofu.Output, error) { return nil, nil },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{},
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:    false,
					ResourceUpToDate:  true,
					ConnectionDetails: managed.ConnectionDetails{},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs:  map[string]extensionsV1.JSON{},
				},
			},
		},
		"WorkspaceExists": {
			reason: "A workspace with resources should return its outputs as connection details",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources: func(ctx context.Context) ([]string, error) {
						return []string{"cool_resource.very"}, nil
					},
					MockOutputs: func(ctx context.Context) ([]opentofu.Output, error) {
						return []opentofu.Output{
							{Name: "string", Type: opentofu.OutputTypeString, Sensitive: false},
							{Name: "object", Type: opentofu.OutputTypeObject, Sensitive: true},
						}, nil
					},
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							PlanArgs: []string{"-refresh=false"},
						},
					},
				},
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
					ConnectionDetails: managed.ConnectionDetails{
						"string": {},
						"object": []byte("null"), // Because we JSON decode the the value, which is any{}
					},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs: map[string]extensionsV1.JSON{
						"string": {Raw: []byte("null")},
					},
				},
			},
		},
		"WorkspaceExistsOnlyOutputs": {
			reason: "A workspace with only outputs and no resources should set ResourceExists to true",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources: func(ctx context.Context) ([]string, error) {
						return nil, nil
					},
					MockOutputs: func(ctx context.Context) ([]opentofu.Output, error) {
						return []opentofu.Output{
							{Name: "string", Type: opentofu.OutputTypeString, Sensitive: false},
							{Name: "object", Type: opentofu.OutputTypeObject, Sensitive: true},
						}, nil
					},
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							PlanArgs: []string{"-refresh=false"},
						},
					},
				},
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
					ConnectionDetails: managed.ConnectionDetails{
						"string": {},
						"object": []byte("null"), // Because we JSON decode the the value, which is any{}
					},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs: map[string]extensionsV1.JSON{
						"string": {Raw: []byte("null")},
					},
				},
			},
		},
		"RemoteSourcePreserved": {
			reason: "RemoteSource field set in Connect should be preserved through Observe call",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources: func(ctx context.Context) ([]string, error) {
						return []string{"cool_resource.very"}, nil
					},
					MockOutputs: func(ctx context.Context) ([]opentofu.Output, error) {
						return []opentofu.Output{
							{Name: "string", Type: opentofu.OutputTypeString, Sensitive: false},
						}, nil
					},
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							Source: v1beta1.ModuleSourceRemote,
							Module: "git::https://github.com/org/repo?ref=v1.0.0",
						},
					},
					Status: v1beta1.WorkspaceStatus{
						AtProvider: v1beta1.WorkspaceObservation{
							RemoteSource: "git::https://github.com/org/repo?ref=v1.0.0",
						},
					},
				},
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
					ConnectionDetails: managed.ConnectionDetails{
						"string": []byte{},
					},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs: map[string]extensionsV1.JSON{
						"string": {Raw: []byte("null")},
					},
					RemoteSource: "git::https://github.com/org/repo?ref=v1.0.0",
				},
			},
		},
		"ConnectionSecretStaleKeys": {
			reason: "A connection secret key that is no longer an output should get a nil value, so that publishing removes it",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources: func(ctx context.Context) ([]string, error) {
						return []string{"cool_resource.very"}, nil
					},
					MockOutputs: stringOutput,
				},
				kube: &test.MockClient{
					MockGet: connSecretGetFn(connSecretKey, map[string][]byte{
						"string": []byte("old"),
						"stale":  []byte("gone"),
					}),
				},
			},
			args: args{
				mg: connSecretWorkspace(),
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
					ConnectionDetails: managed.ConnectionDetails{
						"string": []byte{},
						"stale":  nil,
					},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs: map[string]extensionsV1.JSON{
						"string": {Raw: []byte("null")},
					},
				},
			},
		},
		"ConnectionSecretNotFound": {
			reason: "A connection secret that doesn't exist in the Workspace's namespace should leave the connection details as the outputs",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources: func(ctx context.Context) ([]string, error) {
						return []string{"cool_resource.very"}, nil
					},
					MockOutputs: stringOutput,
				},
				kube: &test.MockClient{
					MockGet: connSecretGetFn(client.ObjectKey{Namespace: "other", Name: connSecretKey.Name}, map[string][]byte{
						"stale": []byte("gone"),
					}),
				},
			},
			args: args{
				mg: connSecretWorkspace(),
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
					ConnectionDetails: managed.ConnectionDetails{
						"string": []byte{},
					},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs: map[string]extensionsV1.JSON{
						"string": {Raw: []byte("null")},
					},
				},
			},
		},
		"GetConnectionSecretError": {
			reason: "We should return any error we encounter getting the connection secret",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources: func(ctx context.Context) ([]string, error) {
						return []string{"cool_resource.very"}, nil
					},
					MockOutputs: stringOutput,
				},
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(errBoom),
				},
			},
			args: args{
				mg: connSecretWorkspace(),
			},
			want: want{
				err: errors.Wrap(errBoom, errGetConnSecret),
			},
		},
		"DeletedSkipsConnectionSecret": {
			reason: "A deleted Workspace shouldn't read the connection secret, so an error getting it can't block the deletion",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources: func(ctx context.Context) ([]string, error) {
						return []string{"cool_resource.very"}, nil
					},
					MockOutputs: stringOutput,
				},
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(errBoom),
				},
			},
			args: args{
				mg: func() *v1beta1.Workspace {
					cr := connSecretWorkspace()
					cr.SetDeletionTimestamp(&now)
					return cr
				}(),
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
					ConnectionDetails: managed.ConnectionDetails{
						"string": []byte{},
					},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs: map[string]extensionsV1.JSON{
						"string": {Raw: []byte("null")},
					},
				},
			},
		},
		"EmptyStateKeepsConnectionSecret": {
			reason: "A state without resources or outputs shouldn't remove connection secret keys before Create has run",
			fields: fields{
				tofu: &MockTofu{
					MockDiff:             func(ctx context.Context, o ...opentofu.Option) (bool, error) { return false, nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockResources:        func(ctx context.Context) ([]string, error) { return nil, nil },
					MockOutputs:          func(ctx context.Context) ([]opentofu.Output, error) { return nil, nil },
				},
				kube: &test.MockClient{
					MockGet: connSecretGetFn(connSecretKey, map[string][]byte{
						"string": []byte("old"),
					}),
				},
			},
			args: args{
				mg: connSecretWorkspace(),
			},
			want: want{
				o: managed.ExternalObservation{
					ResourceExists:    false,
					ResourceUpToDate:  true,
					ConnectionDetails: managed.ConnectionDetails{},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs:  map[string]extensionsV1.JSON{},
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := external{tofu: tc.fields.tofu, kube: tc.fields.kube, logger: logging.NewNopLogger()}
			got, err := e.Observe(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\ne.Observe(...): -want error, +got error:\n%s\n", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.o, got); diff != "" {
				t.Errorf("\n%s\ne.Observe(...): -want, +got:\n%s\n", tc.reason, diff)
			}
			if tc.args.mg != nil {
				if diff := cmp.Diff(tc.want.wo, tc.args.mg.(*v1beta1.Workspace).Status.AtProvider); diff != "" {
					t.Errorf("\n%s\ne.Observe(...): -want, +got:\n%s\n", tc.reason, diff)
				}
			}
		})
	}
}

func TestCreate(t *testing.T) {
	errBoom := errors.New("boom")

	type fields struct {
		tofu tofuclient
		kube client.Client
	}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	type want struct {
		c   managed.ExternalCreation
		wo  v1beta1.WorkspaceObservation
		err error
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   want
	}{
		"NotAWorkspaceError": {
			reason: "We should return an error if the supplied managed resource is not a Workspace",
			args: args{
				mg: nil,
			},
			want: want{
				err: errors.New(errNotWorkspace),
			},
		},
		"GetConfigMapError": {
			reason: "We should return any error we encounter getting tfvars from a ConfigMap",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.ConfigMap); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarFiles: []v1beta1.VarFile{
								{
									Source:                v1beta1.VarFileSourceConfigMapKey,
									ConfigMapKeyReference: &v1beta1.KeyReference{},
								},
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrap(errors.Wrap(errBoom, errVarFile), errOptions),
			},
		},
		"GetSecretError": {
			reason: "We should return any error we encounter getting tfvars from a Secret",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.Secret); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarFiles: []v1beta1.VarFile{
								{
									Source:             v1beta1.VarFileSourceSecretKey,
									SecretKeyReference: &v1beta1.KeyReference{},
								},
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrap(errors.Wrap(errBoom, errVarFile), errOptions),
			},
		},
		"GetVarMapError": {
			reason: "We should return any error we encounter getting tfvars from varmap",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.Secret); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarMap: &runtime.RawExtension{
								Raw: []byte("I'm not JSON"),
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrap(errors.Wrap(errors.New("json: error calling MarshalJSON for type *runtime.RawExtension: cannot convert RawExtension with unrecognized content type to unstructured"), errVarMap), errOptions),
			},
		},
		"ApplyError": {
			reason: "We should return any error we encounter applying our tofu configuration",
			fields: fields{
				tofu: &MockTofu{
					MockApply: func(_ context.Context, _ ...opentofu.Option) error { return errBoom },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{},
			},
			want: want{
				err: errors.Wrap(errBoom, errApply),
			},
		},
		"OutputsError": {
			reason: "We should return any error we encounter getting our tofu outputs",
			fields: fields{
				tofu: &MockTofu{
					MockApply:   func(_ context.Context, _ ...opentofu.Option) error { return nil },
					MockOutputs: func(ctx context.Context) ([]opentofu.Output, error) { return nil, errBoom },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{},
			},
			want: want{
				err: errors.Wrap(errBoom, errOutputs),
			},
		},
		"Success": {
			reason: "We should refresh our connection details with any updated outputs after successfully applying the tofu configuration",
			fields: fields{
				tofu: &MockTofu{
					MockApply:            func(_ context.Context, _ ...opentofu.Option) error { return nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockOutputs: func(ctx context.Context) ([]opentofu.Output, error) {
						return []opentofu.Output{
							{Name: "string", Type: opentofu.OutputTypeString, Sensitive: true},
							{Name: "object", Type: opentofu.OutputTypeObject, Sensitive: false},
						}, nil
					},
				},
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							ApplyArgs: []string{"-refresh=false"},
							Vars:      []v1beta1.Var{{Key: "super", Value: "cool"}},
							VarFiles: []v1beta1.VarFile{
								{
									Source:                v1beta1.VarFileSourceConfigMapKey,
									ConfigMapKeyReference: &v1beta1.KeyReference{},
								},
								{
									Source:             v1beta1.VarFileSourceSecretKey,
									SecretKeyReference: &v1beta1.KeyReference{},
									Format:             &v1beta1.FileFormatJSON,
								},
							},
						},
					},
				},
			},
			want: want{
				c: managed.ExternalCreation{
					ConnectionDetails: managed.ConnectionDetails{
						"string": {},
						"object": []byte("null"), // Because we JSON decode the value, which is any{}
					},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs: map[string]extensionsV1.JSON{
						"object": {Raw: []byte("null")},
					},
				},
			},
		},
		"ConnectionSecretStaleKeys": {
			reason: "A connection secret key that is no longer an output after the apply should get a nil value, so that publishing removes it",
			fields: fields{
				tofu: &MockTofu{
					MockApply:            func(_ context.Context, _ ...opentofu.Option) error { return nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockOutputs: func(ctx context.Context) ([]opentofu.Output, error) {
						return []opentofu.Output{{Name: "string", Type: opentofu.OutputTypeString}}, nil
					},
				},
				kube: &test.MockClient{
					MockGet: connSecretGetFn(client.ObjectKey{Namespace: "default", Name: "conn"}, map[string][]byte{
						"string": []byte("old"),
						"stale":  []byte("gone"),
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							WriteConnectionSecretToReference: &xpv2.LocalSecretReference{Name: "conn"},
						},
					},
				},
			},
			want: want{
				c: managed.ExternalCreation{
					ConnectionDetails: managed.ConnectionDetails{
						"string": []byte{},
						"stale":  nil,
					},
				},
				wo: v1beta1.WorkspaceObservation{
					Checksum: tfChecksum,
					Outputs: map[string]extensionsV1.JSON{
						"string": {Raw: []byte("null")},
					},
				},
			},
		},
		"GetConnectionSecretError": {
			reason: "We should return any error we encounter getting the connection secret",
			fields: fields{
				tofu: &MockTofu{
					MockApply:            func(_ context.Context, _ ...opentofu.Option) error { return nil },
					MockGenerateChecksum: func(ctx context.Context) (string, error) { return tfChecksum, nil },
					MockOutputs:          func(ctx context.Context) ([]opentofu.Output, error) { return nil, nil },
				},
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(errBoom),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
					Spec: v1beta1.WorkspaceSpec{
						ManagedResourceSpec: xpv2.ManagedResourceSpec{
							WriteConnectionSecretToReference: &xpv2.LocalSecretReference{Name: "conn"},
						},
					},
				},
			},
			want: want{
				err: errors.Wrap(errBoom, errGetConnSecret),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := external{tofu: tc.fields.tofu, kube: tc.fields.kube, logger: logging.NewNopLogger()}
			got, err := e.Create(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\ne.Create(...): -want error, +got error:\n%s\n", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.c, got); diff != "" {
				t.Errorf("\n%s\ne.Create(...): -want, +got:\n%s\n", tc.reason, diff)
			}
			if tc.args.mg != nil {
				if diff := cmp.Diff(tc.want.wo, tc.args.mg.(*v1beta1.Workspace).Status.AtProvider); diff != "" {
					t.Errorf("\n%s\ne.Observe(...): -want, +got:\n%s\n", tc.reason, diff)
				}
			}
		})
	}
}

func TestDelete(t *testing.T) {
	errBoom := errors.New("boom")

	type fields struct {
		tofu tofuclient
		kube client.Client
	}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   error
	}{
		"NotAWorkspaceError": {
			reason: "We should return an error if the supplied managed resource is not a Workspace",
			args: args{
				mg: nil,
			},
			want: errors.New(errNotWorkspace),
		},
		"GetConfigMapError": {
			reason: "We should return any error we encounter getting tfvars from a ConfigMap",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.ConfigMap); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarFiles: []v1beta1.VarFile{
								{
									Source:                v1beta1.VarFileSourceConfigMapKey,
									ConfigMapKeyReference: &v1beta1.KeyReference{},
								},
							},
						},
					},
				},
			},
			want: errors.Wrap(errors.Wrap(errBoom, errVarFile), errOptions),
		},
		"GetSecretError": {
			reason: "We should return any error we encounter getting tfvars from a Secret",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.Secret); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarFiles: []v1beta1.VarFile{
								{
									Source:             v1beta1.VarFileSourceSecretKey,
									SecretKeyReference: &v1beta1.KeyReference{},
								},
							},
						},
					},
				},
			},
			want: errors.Wrap(errors.Wrap(errBoom, errVarFile), errOptions),
		},
		"GetVarMapError": {
			reason: "We should return any error we encounter getting tfvars from varmap",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						if _, ok := obj.(*corev1.Secret); ok {
							return errBoom
						}
						return nil
					}),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							VarMap: &runtime.RawExtension{
								Raw: []byte("I'm not JSON"),
							},
						},
					},
				},
			},
			want: errors.Wrap(errors.Wrap(errors.New("json: error calling MarshalJSON for type *runtime.RawExtension: cannot convert RawExtension with unrecognized content type to unstructured"), errVarMap), errOptions),
		},
		"DestroyError": {
			reason: "We should return any error we encounter destroying our tofu configuration",
			fields: fields{
				tofu: &MockTofu{
					MockDestroy: func(_ context.Context, _ ...opentofu.Option) error { return errBoom },
				},
			},
			args: args{
				mg: &v1beta1.Workspace{},
			},
			want: errors.Wrap(errBoom, errDestroy),
		},
		"Success": {
			reason: "We should not return an error if we successfully destroy the tofu configuration",
			fields: fields{
				tofu: &MockTofu{
					MockDestroy: func(_ context.Context, _ ...opentofu.Option) error { return nil },
				},
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil),
				},
			},
			args: args{
				mg: &v1beta1.Workspace{
					Spec: v1beta1.WorkspaceSpec{
						ForProvider: v1beta1.WorkspaceParameters{
							DestroyArgs: []string{"-refresh=false"},
							Vars:        []v1beta1.Var{{Key: "super", Value: "cool"}},
							VarFiles: []v1beta1.VarFile{
								{
									Source:                v1beta1.VarFileSourceConfigMapKey,
									ConfigMapKeyReference: &v1beta1.KeyReference{},
								},
								{
									Source:             v1beta1.VarFileSourceSecretKey,
									SecretKeyReference: &v1beta1.KeyReference{},
									Format:             &v1beta1.FileFormatJSON,
								},
							},
						},
					},
				},
			},
			want: nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := external{tofu: tc.fields.tofu, kube: tc.fields.kube, logger: logging.NewNopLogger()}
			_, err := e.Delete(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\ne.Delete(...): -want error, +got error:\n%s\n", tc.reason, diff)
			}
		})
	}
}

func TestWorkspaceDir(t *testing.T) {
	root := filepath.Join(tfDir, "no-you-id")
	cases := map[string]struct {
		entrypoint string
		want       string
		err        error
	}{
		"Empty":          {entrypoint: "", want: root},
		"Subdirectory":   {entrypoint: "examples/basic", want: filepath.Join(root, "examples", "basic")},
		"CleanedInside":  {entrypoint: "a/../b", want: filepath.Join(root, "b")},
		"DotsAsName":     {entrypoint: "....//other", want: filepath.Join(root, "....", "other")},
		"Parent":         {entrypoint: "..", err: errors.New(errEntrypoint)},
		"ParentSibling":  {entrypoint: "../other", err: errors.New(errEntrypoint)},
		"NestedEscape":   {entrypoint: "sub/../../other", err: errors.New(errEntrypoint)},
		"AbsoluteInside": {entrypoint: "/sub", want: filepath.Join(root, "sub")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := workspaceDir(root, tc.entrypoint)
			if diff := cmp.Diff(tc.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("workspaceDir(...): -want error, +got error:\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("workspaceDir(...): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestConnectGitCredDirPerWorkspace(t *testing.T) {
	t.Setenv(gitcred.EnvVar, "")
	os.Unsetenv(gitcred.EnvVar)

	var mu sync.Mutex
	got := map[string][]string{}
	c := &connector{
		kube: &test.MockClient{
			MockGet: func(_ context.Context, key client.ObjectKey, obj client.Object) error {
				if pc, ok := obj.(*v1beta1.ClusterProviderConfig); ok && key.Name == "with-git" {
					pc.Spec.Credentials = []v1beta1.ProviderCredentials{{Filename: gitCredentialsFilename, Source: xpv2.CredentialsSourceNone}}
				}
				return nil
			},
			MockScheme: func() *runtime.Scheme {
				s := runtime.NewScheme()
				if err := namespaced.AddToScheme(s); err != nil {
					t.Fatal(err)
				}
				return s
			},
		},
		usage:  clients.ModernTrackerFn(func(_ context.Context, _ resource.ModernManaged) error { return nil }),
		logger: logging.NewNopLogger(),
		fs:     afero.Afero{Fs: afero.NewMemMapFs()},
		tofu: func(dir string, _ bool, _ bool, _ logging.Logger, envs ...string) tofuclient {
			mu.Lock()
			got[filepath.Base(dir)] = envs
			mu.Unlock()
			return &MockTofu{
				MockInit:      func(_ context.Context, _ ...opentofu.InitOption) error { return nil },
				MockWorkspace: func(_ context.Context, _ string) error { return nil },
			}
		},
	}

	// Another controller pulling a module sets GIT_CRED_DIR in the process
	// while these Workspaces connect.
	stop := make(chan struct{})
	var other sync.WaitGroup
	other.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_ = gitcred.WithDir("/tmp/tofu/other-controller", func() error { time.Sleep(time.Millisecond); return nil })
			}
		}
	})

	want := map[string][]string{}
	var wg sync.WaitGroup
	for i := range 16 {
		uid, pc := fmt.Sprintf("ws-%d", i), "without-git"
		want[uid] = []string{"GIT_CRED_DIR="}
		if i%2 == 0 {
			pc = "with-git"
			want[uid] = []string{"GIT_CRED_DIR=" + filepath.Join("/tmp", tfDir, uid)}
		}
		ws := &v1beta1.Workspace{
			ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Namespace: "default"},
			Spec: v1beta1.WorkspaceSpec{
				ManagedResourceSpec: xpv2.ManagedResourceSpec{ProviderConfigReference: &xpv2.ProviderConfigReference{Kind: "ClusterProviderConfig", Name: pc}},
				ForProvider:         v1beta1.WorkspaceParameters{Module: "// inline", Source: v1beta1.ModuleSourceInline},
			},
		}
		wg.Go(func() {
			if _, err := c.Connect(context.Background(), ws); err != nil {
				t.Errorf("Connect(%s): %v", uid, err)
			}
		})
	}
	wg.Wait()
	close(stop)
	other.Wait()

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("envs passed to tofu: -want, +got:\n%s", diff)
	}
	if v, set := os.LookupEnv(gitcred.EnvVar); set {
		t.Errorf("%s still set after Connect: %q", gitcred.EnvVar, v)
	}
}
