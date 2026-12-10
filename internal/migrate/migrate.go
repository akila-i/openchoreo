// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package migrate moves an OpenChoreo installation to OpenRiti: it copies the openchoreo.dev
// resources of the control plane to openriti.dev, and moves the objects on the planes through
// the label migration phases, legacy, hybrid and new.
package migrate

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

// FieldManager is the field manager of the writes the migration makes in its own name.
const FieldManager = "openriti-migrate"

// Options holds what every command needs.
type Options struct {
	// Kubeconfig and Context select the control plane cluster. Empty means the default
	// loading rules and the current context.
	Kubeconfig string
	Context    string
	// ControlPlaneNamespace is where the control plane chart is installed.
	ControlPlaneNamespace string
	// Planes maps a plane, as PlaneKey names it, to the kubeconfig and context that reach
	// its cluster. A plane that is not listed is reached with the control plane's.
	Planes map[string]PlaneTarget
	DryRun bool
	Out    io.Writer
	// Helm is the helm binary the relocation drives.
	Helm string
	// Poll and Timeout bound the waits.
	Poll    time.Duration
	Timeout time.Duration
}

// PlaneTarget is the kubeconfig and context of a plane's cluster.
type PlaneTarget struct {
	Kubeconfig string
	Context    string
}

// ParsePlaneFlag parses KEY=[KUBECONFIG][@CONTEXT].
func ParsePlaneFlag(v string) (string, PlaneTarget, error) {
	key, target, ok := strings.Cut(v, "=")
	if !ok || key == "" || target == "" {
		return "", PlaneTarget{}, fmt.Errorf("plane %q: want KIND/[NAMESPACE/]NAME=[KUBECONFIG][@CONTEXT]", v)
	}
	path, kubeContext, _ := strings.Cut(target, "@")
	return key, PlaneTarget{Kubeconfig: path, Context: kubeContext}, nil
}

// Scheme holds the types the migration reads and writes.
func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = apiextensionsv1.AddToScheme(s)
	_ = admissionregistrationv1.AddToScheme(s)
	_ = openchoreov1alpha1.AddToScheme(s)
	return s
}

// Migrator runs the migration commands against one control plane.
type Migrator struct {
	opts   Options
	cp     client.Client
	cpRest *rest.Config
	planes map[string]client.Client
}

// New connects to the control plane.
func New(opts Options) (*Migrator, error) {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.Poll == 0 {
		opts.Poll = 2 * time.Second
	}
	if opts.Timeout == 0 {
		opts.Timeout = 10 * time.Minute
	}
	cfg, err := restConfig(opts.Kubeconfig, opts.Context)
	if err != nil {
		return nil, fmt.Errorf("control plane: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: Scheme()})
	if err != nil {
		return nil, fmt.Errorf("control plane client: %w", err)
	}
	return &Migrator{opts: opts, cp: c, cpRest: cfg, planes: map[string]client.Client{}}, nil
}

// NewWithClients returns a Migrator over given clients, for tests.
func NewWithClients(opts Options, cp client.Client, planes map[string]client.Client) *Migrator {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.Poll == 0 {
		opts.Poll = 10 * time.Millisecond
	}
	if opts.Timeout == 0 {
		opts.Timeout = time.Second
	}
	if planes == nil {
		planes = map[string]client.Client{}
	}
	return &Migrator{opts: opts, cp: cp, planes: planes}
}

func restConfig(kubeconfig, kubeContext string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{CurrentContext: kubeContext}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, err
	}
	cfg.QPS, cfg.Burst = 50, 100
	return cfg, nil
}

// planeClient returns the client of a plane's cluster.
func (m *Migrator) planeClient(key string) (client.Client, error) {
	if c, ok := m.planes[key]; ok {
		return c, nil
	}
	target, ok := m.opts.Planes[key]
	if !ok {
		m.planes[key] = m.cp
		return m.cp, nil
	}
	cfg, err := restConfig(target.Kubeconfig, target.Context)
	if err != nil {
		return nil, fmt.Errorf("plane %s: %w", key, err)
	}
	c, err := client.New(cfg, client.Options{Scheme: Scheme()})
	if err != nil {
		return nil, fmt.Errorf("plane %s client: %w", key, err)
	}
	m.planes[key] = c
	return c, nil
}

func (m *Migrator) printf(format string, args ...any) {
	fmt.Fprintf(m.opts.Out, format+"\n", args...)
}

// wait polls cond until it is true, fails, or the timeout passes.
func (m *Migrator) wait(ctx context.Context, what string, cond func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, m.opts.Timeout)
	defer cancel()
	for {
		done, err := cond(ctx)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %s", what)
		case <-time.After(m.opts.Poll):
		}
	}
}
