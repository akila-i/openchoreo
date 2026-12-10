// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// openriti-migrate moves an OpenChoreo installation to OpenRiti.
package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/migrate"
)

const longHelp = `openriti-migrate moves an OpenChoreo 1.3 installation to OpenRiti.

The control plane resources move from the openchoreo.dev API group to openriti.dev, and the
labels, annotations and finalizers from openchoreo.dev/ keys to openriti.dev/ keys. User
workloads keep running throughout.

  1. freeze     stop the controller manager and the API server, make openchoreo.dev read-only
  2. copy       copy every openchoreo.dev object to openriti.dev (apply the OpenRiti CRDs first)
                then upgrade the charts: the OpenRiti controllers take over in the legacy phase,
                and render the planes exactly as OpenChoreo did
  3. verify     check the copies, and how the releases settled
  4. promote    move bindings to the hybrid phase (pods roll once), then to the new phase
                (workloads are recreated around their running pods)
  5. cleanup    remove the openchoreo.dev objects and CRDs

unfreeze undoes freeze, to go back to OpenChoreo before the charts are upgraded.`

func main() {
	opts := migrate.Options{Out: os.Stdout}
	var planes []string
	var deployments []string

	root := &cobra.Command{
		Use:           "openriti-migrate",
		Short:         "Move an OpenChoreo installation to OpenRiti",
		Long:          longHelp,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	flags := root.PersistentFlags()
	flags.StringVar(&opts.Kubeconfig, "kubeconfig", "", "kubeconfig of the control plane cluster")
	flags.StringVar(&opts.Context, "context", "", "kubeconfig context of the control plane cluster")
	flags.StringVar(&opts.ControlPlaneNamespace, "control-plane-namespace", "openchoreo-control-plane",
		"namespace the control plane chart is installed in")
	flags.StringArrayVar(&planes, "plane", nil,
		"cluster of a plane, as KIND/[NAMESPACE/]NAME=[KUBECONFIG][@CONTEXT], e.g. ClusterDataPlane/default=@k3d-dp; "+
			"planes not listed are reached through the control plane's kubeconfig")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "print what would change, change nothing")
	flags.DurationVar(&opts.Timeout, "timeout", 10*time.Minute, "how long to wait for pods and rollouts")

	connect := func() (*migrate.Migrator, error) {
		opts.Planes = map[string]migrate.PlaneTarget{}
		for _, p := range planes {
			key, target, err := migrate.ParsePlaneFlag(p)
			if err != nil {
				return nil, err
			}
			opts.Planes[key] = target
		}
		return migrate.New(opts)
	}

	preflight := &cobra.Command{
		Use:   "preflight",
		Short: "Report what would be copied, and what stops the migration",
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Preflight(cmd.Context())
		},
	}

	freeze := &cobra.Command{
		Use:   "freeze",
		Short: "Stop the controller manager and the API server, and make openchoreo.dev read-only",
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Freeze(cmd.Context(), deployments)
		},
	}
	unfreeze := &cobra.Command{
		Use:   "unfreeze",
		Short: "Undo freeze: allow openchoreo.dev writes and scale the control plane back up",
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Unfreeze(cmd.Context(), deployments)
		},
	}
	for _, c := range []*cobra.Command{freeze, unfreeze} {
		c.Flags().StringSliceVar(&deployments, "deployments", migrate.DefaultFreezeDeployments,
			"control plane Deployments that write openchoreo.dev resources")
	}

	var copyOpts migrate.CopyOptions
	copyCmd := &cobra.Command{
		Use:   "copy",
		Short: "Copy every openchoreo.dev object of the control plane to openriti.dev",
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Copy(cmd.Context(), copyOpts)
		},
	}
	copyCmd.Flags().BoolVar(&copyOpts.Force, "force", false, "copy although the control plane is not frozen")

	verify := &cobra.Command{
		Use:   "verify",
		Short: "Check the copies, and report the phases of the bindings and how their releases settled",
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Verify(cmd.Context())
		},
	}

	var promoteOpts migrate.PromoteOptions
	var phase string
	promote := &cobra.Command{
		Use:   "promote --phase hybrid|new",
		Short: "Move bindings to a label migration phase",
		Long: `Move the selected bindings, and the RenderedReleases they produce, to a label migration phase.

  legacy  openchoreo.dev keys only, as OpenChoreo rendered the planes
  hybrid  selectors keep the openchoreo.dev keys, labels carry both; each pod rolls once
  new     selectors use the openriti.dev keys; Deployments, StatefulSets and DaemonSets are
          deleted with their pods orphaned and created again, and adopt the pods without a restart

A binding moves one phase at a time, and to or from new only once its releases settled.
Project bindings move first.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := labelphase.Parse(phase)
			if err != nil {
				return err
			}
			promoteOpts.Phase = p
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Promote(cmd.Context(), promoteOpts)
		},
	}
	pf := promote.Flags()
	pf.StringVar(&phase, "phase", "", "phase to move to: "+strings.Join(phaseNames(), ", "))
	pf.StringVarP(&promoteOpts.Namespace, "namespace", "n", "", "only bindings in this control plane namespace")
	pf.StringVar(&promoteOpts.Project, "project", "", "only bindings of this project")
	pf.StringVar(&promoteOpts.Environment, "environment", "", "only bindings to this environment")
	pf.StringVar(&promoteOpts.Component, "component", "", "only the ReleaseBindings of this component")
	pf.BoolVar(&promoteOpts.Wait, "wait", false, "wait until the releases settled in the phase")
	pf.BoolVar(&promoteOpts.Force, "force", false, "skip the checks on the current phase and on settled releases")
	_ = promote.MarkFlagRequired("phase")

	var cleanupOpts migrate.CleanupOptions
	cleanup := &cobra.Command{
		Use:   "cleanup",
		Short: "Remove the openchoreo.dev objects and CRDs",
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Cleanup(cmd.Context(), cleanupOpts)
		},
	}
	cleanup.Flags().BoolVar(&cleanupOpts.Planes, "planes", false,
		"also remove the openchoreo.dev alert rules and their CRD from the observability planes")
	cleanup.Flags().BoolVar(&cleanupOpts.Force, "force", false, "remove the old objects although some have no copy")

	root.AddCommand(preflight, freeze, unfreeze, copyCmd, verify, promote, cleanup)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func phaseNames() []string {
	names := make([]string, 0, len(labelphase.Phases))
	for _, p := range labelphase.Phases {
		names = append(names, string(p))
	}
	return names
}
