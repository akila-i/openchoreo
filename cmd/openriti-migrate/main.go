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
labels, annotations and finalizers from openchoreo.dev/ keys to openriti.dev/ keys. The planes
move from the openchoreo-* namespaces to openriti-* ones, installed from the OpenRiti charts.
User workloads keep running throughout.

  1. freeze     stop the controller manager and the API server, make openchoreo.dev read-only
  2. copy       copy every openchoreo.dev object to openriti.dev (apply the CRDs of the
                OpenRiti control plane chart first)
  3. verify     check the copies
  4. relocate   move a plane's namespace, then install its OpenRiti chart there: the control
                plane first, whose controllers take over in the legacy phase and render the
                planes exactly as OpenChoreo did, then each data and observability plane,
                followed by register
  5. gateways   cut the routes over to the new gateways
  6. promote    move bindings to the hybrid phase (pods roll once), then to the new phase
                (workloads are recreated around their running pods)
  7. cleanup    remove the openchoreo.dev objects and CRDs, and the old namespaces

unfreeze undoes freeze, to go back to OpenChoreo before the control plane is relocated.`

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
	flags.StringVar(&opts.Helm, "helm", "helm", "helm binary, for the releases relocate and cleanup move")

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
		Use:   "promote --phase hybrid|new|native",
		Short: "Move bindings to a label migration phase",
		Long: `Label the selected bindings with a label migration phase. Their controllers then render
their RenderedReleases in the phase.

  legacy  openchoreo.dev keys only, as OpenChoreo rendered the planes
  hybrid  selectors keep the openchoreo.dev keys, labels carry both; each pod rolls once
  new     selectors use the openriti.dev keys; Deployments, StatefulSets and DaemonSets are
          deleted with their pods orphaned and created again, and adopt the pods without a restart
  native  openriti.dev keys only, as on a fresh OpenRiti install; each pod rolls once. Set
          global.legacyLabelKeys to false on every plane chart first

A binding moves one phase at a time, and to or from new only once its releases settled.
Project bindings move first. A binding without the label is in the new phase while the planes
write the openchoreo.dev keys, and in the native phase after.`,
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

	relocateOpts := migrate.RelocateOptions{Charts: map[string]string{}}
	var charts []string
	relocate := &cobra.Command{
		Use:   "relocate " + strings.Join(migrate.Planes, "|"),
		Short: "Move a plane's namespace to its OpenRiti one",
		Long: `Move a plane's namespace to its OpenRiti one, side by side with the old one.

The new namespace gets the inputs the operator created in the old one: Secrets, ConfigMaps and
ExternalSecrets that no chart, controller or cert-manager manages. A data or observability
plane also gets the CA of the new control plane's cluster gateway. Every volume claim moves
with its volume. The other releases of the namespace, such as kgateway or the observability
modules, are installed again in the new one from the same chart and version, with their
values renamed; a release of CRDs only is adopted instead. An observability plane's workloads
are stopped first.

The values of the plane release, renamed for the OpenRiti chart, are written to a file:
install the chart in the new namespace with them. Then register a data or observability
plane's new agent.`,
		Args:      cobra.ExactArgs(1),
		ValidArgs: migrate.Planes,
		RunE: func(cmd *cobra.Command, args []string) error {
			relocateOpts.Plane = args[0]
			for _, c := range charts {
				name, ref, ok := strings.Cut(c, "=")
				if !ok || name == "" || ref == "" {
					return fmt.Errorf("--chart %q: want NAME=REF", c)
				}
				relocateOpts.Charts[name] = ref
			}
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Relocate(cmd.Context(), relocateOpts)
		},
	}
	rf := relocate.Flags()
	rf.StringVar(&relocateOpts.From, "from", "", "the plane's namespace (default openchoreo-PLANE)")
	rf.StringVar(&relocateOpts.To, "to", "", "the plane's new namespace (default openriti-PLANE)")
	rf.StringVar(&relocateOpts.Release, "release", "", "release name of the OpenRiti plane chart (default openriti-PLANE)")
	rf.StringVar(&relocateOpts.ValuesOut, "values-out", "",
		"file to write the plane chart's values to (default RELEASE-values.yaml)")
	rf.StringArrayVar(&charts, "chart", nil, "reference of a chart the namespace's releases use, as NAME=REF")
	rf.BoolVar(&relocateOpts.Force, "force", false, "relocate although the control plane is not frozen")

	var agentNamespace string
	register := &cobra.Command{
		Use:   "register KIND/[NAMESPACE/]NAME --agent-namespace NS",
		Short: "Trust a plane's new cluster agent, and stop the old one",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Register(cmd.Context(), args[0], agentNamespace)
		},
	}
	register.Flags().StringVar(&agentNamespace, "agent-namespace", "", "namespace of the plane's new cluster agent")
	_ = register.MarkFlagRequired("agent-namespace")

	var gatewaysOpts migrate.GatewaysOptions
	gateways := &cobra.Command{
		Use:   "gateways",
		Short: "Cut the routes over from the old plane gateways to the relocated ones",
		Long: `Cut the routes over from the gateways of the old plane namespaces to the relocated ones.

The controller manager is paused, every route attached to an old gateway is attached to the new
one too, and once the new gateways accept them the old gateways are deleted. The routes are
then detached from the old gateways, the planes and environments are pointed at the new ones,
and the controller manager resumes.

Where a new gateway gets a new address, as on clouds, run with --prepare first: it stops while
both gateways serve the routes, so that DNS can be repointed; then run again to finish.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := connect()
			if err != nil {
				return err
			}
			return m.Gateways(cmd.Context(), gatewaysOpts)
		},
	}
	gateways.Flags().BoolVar(&gatewaysOpts.Prepare, "prepare", false, "stop while both gateways serve the routes")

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
	cleanup.Flags().BoolVar(&cleanupOpts.Releases, "releases", false,
		"also uninstall the releases of the relocated namespaces and delete the namespaces; needs --planes")
	cleanup.PreRunE = func(*cobra.Command, []string) error {
		if cleanupOpts.Releases && !cleanupOpts.Planes {
			return fmt.Errorf("--releases needs --planes, so that no openchoreo.dev alert rule holds up a namespace's deletion")
		}
		return nil
	}

	root.AddCommand(preflight, freeze, unfreeze, copyCmd, verify, relocate, register, gateways, promote, cleanup)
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
