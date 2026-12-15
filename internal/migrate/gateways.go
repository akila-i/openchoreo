// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// The gateways stay where OpenChoreo created them, in the old plane namespaces: the OpenRiti
// charts are installed without gateways of their own, and route through the old ones. A later
// release moves them.

const (
	gatewayGroup = "gateway.networking.k8s.io"
	// gatewayName is the Gateway each plane chart creates.
	gatewayName = "gateway-default"
	// managerContainer is the container of the controller manager Deployment.
	managerContainer = "manager"
	// annotationParentRefs holds the parentRefs a route of an old plane release had before
	// relocate detached it from the gateways that stay, for rollback.
	annotationParentRefs = "openriti.dev/migrate-parent-refs"
	// maxInfrastructureLabels is the number of spec.infrastructure.labels Gateway API allows.
	maxInfrastructureLabels = 8
)

var (
	gatewayGVK = schema.GroupVersionKind{Group: gatewayGroup, Version: "v1", Kind: gatewayKind}
	routeGVKs  = []schema.GroupVersionKind{
		{Group: gatewayGroup, Version: "v1", Kind: "HTTPRoute"},
		{Group: gatewayGroup, Version: "v1", Kind: "GRPCRoute"},
		{Group: gatewayGroup, Version: "v1alpha2", Kind: "TCPRoute"},
		{Group: gatewayGroup, Version: "v1alpha2", Kind: "TLSRoute"},
	}
	planeKindsWithAgent = []string{
		"ClusterDataPlane", "DataPlane", "ClusterObservabilityPlane", "ObservabilityPlane",
		"ClusterWorkflowPlane", "WorkflowPlane",
	}
)

// Register trusts a plane's new cluster agent: it writes the agent's CA into the plane
// resource, and scales down the agent of the namespace the agent's namespace replaces.
func (m *Migrator) Register(ctx context.Context, plane, agentNamespace string) error {
	parts := strings.Split(plane, "/")
	if len(parts) < 2 || len(parts) > 3 || !slices.Contains(planeKindsWithAgent, parts[0]) {
		return fmt.Errorf("plane %q: want KIND/[NAMESPACE/]NAME, KIND one of %s", plane, strings.Join(planeKindsWithAgent, ", "))
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(parts[0]))
	key := client.ObjectKey{Name: parts[len(parts)-1]}
	if len(parts) == 3 {
		key.Namespace = parts[1]
	}
	if err := m.cp.Get(ctx, key, obj); err != nil {
		return fmt.Errorf("%s: %w", plane, err)
	}
	var ca string
	if err := m.wait(ctx, "the CA of the agent in "+agentNamespace, func(ctx context.Context) (bool, error) {
		secret := &corev1.Secret{}
		err := m.cp.Get(ctx, client.ObjectKey{Namespace: agentNamespace, Name: "cluster-agent-tls"}, secret)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		ca = string(secret.Data["ca.crt"])
		return ca != "", err
	}); err != nil {
		return err
	}
	current, _, _ := unstructured.NestedString(obj.Object, "spec", "clusterAgent", "clientCA", "value")
	if current != ca {
		m.printf("trusting the agent in %s for %s", agentNamespace, plane)
		if !m.opts.DryRun {
			body, err := json.Marshal(map[string]any{"spec": map[string]any{"clusterAgent": map[string]any{
				"clientCA": map[string]any{"value": ca, "secretKeyRef": nil},
			}}})
			if err != nil {
				return err
			}
			if err := m.cp.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
				return fmt.Errorf("%s: %w", plane, err)
			}
		}
	}
	ns := &corev1.Namespace{}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: agentNamespace}, ns); err != nil {
		return err
	}
	from := ns.Annotations[annotationRelocatedFrom]
	if from == "" || m.opts.DryRun {
		return nil
	}
	agents := &appsv1.DeploymentList{}
	if err := m.cp.List(ctx, agents, client.InNamespace(from), client.MatchingLabels{labelComponent: "cluster-agent"}); err != nil {
		return err
	}
	for i := range agents.Items {
		if err := m.scaleToZero(ctx, &agents.Items[i], &agents.Items[i].Spec.Replicas); err != nil {
			return err
		}
	}
	return nil
}

// gatewaysIn lists the Gateways of a namespace.
func (m *Migrator) gatewaysIn(ctx context.Context, ns string) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gatewayGVK.GroupVersion().WithKind("GatewayList"))
	if err := m.cp.List(ctx, list, client.InNamespace(ns)); err != nil {
		if apimeta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list gateways in %s: %w", ns, err)
	}
	return list.Items, nil
}

// labelGateways adds, to the infrastructure labels of the Gateways of an old plane namespace,
// the openriti.dev key of each openchoreo.dev one. kgateway labels the proxy pods with them,
// so the network policies of the native phase, which admit openriti.dev/system-component,
// still admit the gateways. The proxies roll once.
func (m *Migrator) labelGateways(ctx context.Context, ns string) error {
	gateways, err := m.gatewaysIn(ctx, ns)
	if err != nil {
		return err
	}
	for i := range gateways {
		gw := &gateways[i]
		current, _, _ := unstructured.NestedStringMap(gw.Object, "spec", "infrastructure", "labels")
		add := map[string]string{}
		for k, v := range current {
			if labels.IsLegacy(k) {
				if _, ok := current[labels.Canonical(k)]; !ok {
					add[labels.Canonical(k)] = v
				}
			}
		}
		if len(add) == 0 {
			continue
		}
		if n := len(current) + len(add); n > maxInfrastructureLabels {
			return fmt.Errorf("gateway %s/%s: adding the openriti.dev keys gives it %d infrastructure labels, but Gateway API "+
				"allows %d; remove some from spec.infrastructure.labels", ns, gw.GetName(), n, maxInfrastructureLabels)
		}
		m.printf("labeling the pods of gateway %s/%s with the openriti.dev keys", ns, gw.GetName())
		body, err := json.Marshal(map[string]any{"spec": map[string]any{"infrastructure": map[string]any{"labels": add}}})
		if err != nil {
			return err
		}
		if err := m.cp.Patch(ctx, gw, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("gateway %s/%s: %w", ns, gw.GetName(), err)
		}
	}
	return nil
}

// detachReleaseRoutes detaches the routes an old plane release created in its namespace from
// the gateways there, which stay. The OpenRiti chart attaches routes with the same hostnames
// to those gateways, and Gateway API gives a conflict to the older route. The parentRefs are
// recorded for rollback.
func (m *Migrator) detachReleaseRoutes(ctx context.Context, ns, release string) error {
	for _, gvk := range routeGVKs {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.cp.List(ctx, list, client.InNamespace(ns)); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list %s in %s: %w", gvk.Kind, ns, err)
		}
		for i := range list.Items {
			r := &list.Items[i]
			if r.GetAnnotations()[helmReleaseName] != release {
				continue
			}
			refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
			kept := slices.DeleteFunc(slices.Clone(refs), func(ref any) bool { return namesGatewayIn(ref, ns) })
			if len(kept) == len(refs) {
				continue
			}
			patch := map[string]any{"spec": map[string]any{"parentRefs": kept}}
			if _, recorded := r.GetAnnotations()[annotationParentRefs]; !recorded {
				original, err := json.Marshal(refs)
				if err != nil {
					return err
				}
				patch["metadata"] = map[string]any{"annotations": map[string]string{annotationParentRefs: string(original)}}
			}
			body, err := json.Marshal(patch)
			if err != nil {
				return err
			}
			m.printf("detaching %s %s/%s, which the OpenRiti chart replaces, from the gateways of %s", gvk.Kind, ns, r.GetName(), ns)
			if err := m.cp.Patch(ctx, r, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
				return fmt.Errorf("%s %s/%s: %w", gvk.Kind, ns, r.GetName(), err)
			}
		}
	}
	return nil
}

// namesGatewayIn reports whether a parentRef of a route in ns names a Gateway in ns.
func namesGatewayIn(ref any, ns string) bool {
	m, _ := ref.(map[string]any)
	if group, ok := m["group"].(string); ok && group != gatewayGroup {
		return false
	}
	if kind, ok := m["kind"].(string); ok && kind != gatewayKind {
		return false
	}
	refNS, ok := m["namespace"].(string)
	return !ok || refNS == ns
}

// planeGateways returns the gateways, as NAMESPACE/NAME, that data planes and environments
// route through.
func (m *Migrator) planeGateways(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	add := func(g *openchoreov1alpha1.GatewaySpec) {
		for _, ep := range gatewayEndpoints(g) {
			out[ep.Namespace+"/"+ep.Name] = true
		}
	}
	dps := &openchoreov1alpha1.DataPlaneList{}
	if err := m.cp.List(ctx, dps); err != nil {
		return nil, fmt.Errorf("list DataPlanes: %w", err)
	}
	for i := range dps.Items {
		add(&dps.Items[i].Spec.Gateway)
	}
	cdps := &openchoreov1alpha1.ClusterDataPlaneList{}
	if err := m.cp.List(ctx, cdps); err != nil {
		return nil, fmt.Errorf("list ClusterDataPlanes: %w", err)
	}
	for i := range cdps.Items {
		add(&cdps.Items[i].Spec.Gateway)
	}
	envs := &openchoreov1alpha1.EnvironmentList{}
	if err := m.cp.List(ctx, envs); err != nil {
		return nil, fmt.Errorf("list Environments: %w", err)
	}
	for i := range envs.Items {
		add(&envs.Items[i].Spec.Gateway)
	}
	return out, nil
}

// gatewayEndpoints returns the gateway endpoints a GatewaySpec sets.
func gatewayEndpoints(g *openchoreov1alpha1.GatewaySpec) []*openchoreov1alpha1.GatewayEndpointSpec {
	var out []*openchoreov1alpha1.GatewayEndpointSpec
	for _, n := range []*openchoreov1alpha1.GatewayNetworkSpec{g.Ingress, g.Egress} {
		if n == nil {
			continue
		}
		for _, ep := range []*openchoreov1alpha1.GatewayEndpointSpec{n.External, n.Internal} {
			if ep != nil {
				out = append(out, ep)
			}
		}
	}
	return out
}

// gatewayLabelProblems returns the gateways the data planes and environments route through
// whose pods carry openchoreo.dev/system-component but not its openriti.dev key: the network
// policies of the native phase would stop them from reaching the workloads.
func (m *Migrator) gatewayLabelProblems(ctx context.Context) ([]string, error) {
	named, err := m.planeGateways(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(named))
	for k := range named {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var problems []string
	for _, key := range keys {
		ns, name, _ := strings.Cut(key, "/")
		gw := &unstructured.Unstructured{}
		gw.SetGroupVersionKind(gatewayGVK)
		if err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, gw); err != nil {
			if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("gateway %s: %w", key, err)
		}
		current, _, _ := unstructured.NestedStringMap(gw.Object, "spec", "infrastructure", "labels")
		_, legacy := current[labels.Legacy(labels.LabelKeySystemComponent)]
		if _, ok := current[labels.LabelKeySystemComponent]; legacy && !ok {
			problems = append(problems, fmt.Sprintf("gateway %s labels its pods with %s only, which the network policies of "+
				"the native phase do not admit; relocate the plane again, or add %s to its spec.infrastructure.labels",
				key, labels.Legacy(labels.LabelKeySystemComponent), labels.LabelKeySystemComponent))
		}
	}
	return problems, nil
}

// forgetParentRefs removes the parentRefs that gateways recorded on routes for rollback, once
// the migration cannot be rolled back.
func (m *Migrator) forgetParentRefs(ctx context.Context) error {
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{annotationParentRefs: nil},
	}})
	if err != nil {
		return err
	}
	for _, gvk := range routeGVKs {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list %s: %w", gvk.Kind, err)
		}
		for i := range list.Items {
			r := &list.Items[i]
			if _, ok := r.GetAnnotations()[annotationParentRefs]; !ok || m.opts.DryRun {
				continue
			}
			if err := m.cp.Patch(ctx, r, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
				return fmt.Errorf("%s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
			}
		}
	}
	return nil
}

// waitRolledOut waits until every replica of a Deployment runs its current template.
func (m *Migrator) waitRolledOut(ctx context.Context, d *appsv1.Deployment) error {
	what := "deployment " + d.Namespace + "/" + d.Name + " to roll out"
	return m.wait(ctx, what, func(ctx context.Context) (bool, error) {
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
			return false, err
		}
		s := d.Status
		return s.ObservedGeneration >= d.Generation && s.UpdatedReplicas == ptr.Deref(d.Spec.Replicas, 1) &&
			s.Replicas == s.UpdatedReplicas && s.AvailableReplicas == s.UpdatedReplicas, nil
	})
}
