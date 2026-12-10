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
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

const gatewayGroup = "gateway.networking.k8s.io"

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

// GatewaysOptions tunes Gateways.
type GatewaysOptions struct {
	// Prepare stops before the old gateways are deleted: routes are served by both, so that
	// DNS can move to the new gateways' addresses first.
	Prepare bool
}

// gatewayMove is a gateway of a relocated namespace that has a counterpart in the new one.
type gatewayMove struct {
	name, from, to string
}

// Gateways cuts the routes over from the gateways of the relocated namespaces to the new
// ones. The controller is paused while routes name both gateways, so that it does not
// re-render them; once the old gateways are gone, the plane resources name the new ones and
// the controller resumes.
func (m *Migrator) Gateways(ctx context.Context, opts GatewaysOptions) error {
	moved, err := m.relocatedNamespaces(ctx)
	if err != nil {
		return err
	}
	newCP := moved[m.opts.ControlPlaneNamespace]
	if newCP == "" {
		return fmt.Errorf("relocate the control plane first")
	}
	var moves []gatewayMove
	for from, to := range moved {
		olds, err := m.gatewayNames(ctx, from)
		if err != nil {
			return err
		}
		news, err := m.gatewayNames(ctx, to)
		if err != nil {
			return err
		}
		for _, name := range olds {
			if !slices.Contains(news, name) {
				m.printf("gateway %s/%s has no counterpart in %s, left alone", from, name, to)
			}
		}
		for _, name := range news {
			moves = append(moves, gatewayMove{name: name, from: from, to: to})
		}
	}
	sort.Slice(moves, func(i, j int) bool { return moves[i].from+moves[i].name < moves[j].from+moves[j].name })
	for _, mv := range moves {
		m.printf("gateway %s/%s moves to %s/%s", mv.from, mv.name, mv.to, mv.name)
	}
	if m.opts.DryRun {
		return nil
	}

	controller := &appsv1.Deployment{}
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: newCP, Name: DefaultFreezeDeployments[0]}, controller); err != nil {
		return fmt.Errorf("controller manager in %s: %w", newCP, err)
	}
	if err := m.scaleToZero(ctx, controller, &controller.Spec.Replicas); err != nil {
		return err
	}
	if err := m.waitStopped(ctx, []client.Object{controller}); err != nil {
		return err
	}

	routes, err := m.routesOf(ctx, moves, moved)
	if err != nil {
		return err
	}
	for _, r := range routes {
		if err := m.addParents(ctx, r, moves); err != nil {
			return err
		}
	}
	for _, r := range routes {
		if err := m.waitAccepted(ctx, r, moves); err != nil {
			return err
		}
	}
	if opts.Prepare {
		for _, mv := range moves {
			m.printf("gateway %s/%s serves at %s", mv.to, mv.name, m.gatewayAddresses(ctx, mv.to, mv.name))
		}
		m.printf("routes are served by both gateways and the controller is paused; run gateways again to finish")
		return nil
	}

	for _, mv := range moves {
		gw := &unstructured.Unstructured{}
		gw.SetGroupVersionKind(gatewayGVK)
		gw.SetNamespace(mv.from)
		gw.SetName(mv.name)
		m.printf("deleting gateway %s/%s", mv.from, mv.name)
		if err := client.IgnoreNotFound(m.cp.Delete(ctx, gw)); err != nil {
			return err
		}
	}
	for _, mv := range moves {
		if err := m.waitProgrammed(ctx, mv.to, mv.name); err != nil {
			return err
		}
	}
	for _, r := range routes {
		if err := m.dropOldParents(ctx, r, moves); err != nil {
			return err
		}
	}
	if err := m.repointPlanes(ctx, moved); err != nil {
		return err
	}
	if err := m.cp.Get(ctx, client.ObjectKeyFromObject(controller), controller); err != nil {
		return err
	}
	return m.scaleBack(ctx, controller, &controller.Spec.Replicas)
}

func (m *Migrator) gatewayNames(ctx context.Context, ns string) ([]string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gatewayGVK.GroupVersion().WithKind("GatewayList"))
	if err := m.cp.List(ctx, list, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("list gateways in %s: %w", ns, err)
	}
	names := make([]string, 0, len(list.Items))
	for _, gw := range list.Items {
		names = append(names, gw.GetName())
	}
	return names, nil
}

func (mv gatewayMove) matches(routeNS string, ref map[string]any) bool {
	group, ok := ref["group"].(string)
	if !ok {
		group = gatewayGroup
	}
	kind, ok := ref["kind"].(string)
	if !ok {
		kind = gatewayKind
	}
	ns, ok := ref["namespace"].(string)
	if !ok {
		ns = routeNS
	}
	return group == gatewayGroup && kind == gatewayKind && ns == mv.from && ref["name"] == mv.name
}

// routesOf lists the routes outside the relocated namespaces that name a moving gateway.
// Routes of the old plane releases are left to be deleted with them.
func (m *Migrator) routesOf(ctx context.Context, moves []gatewayMove, moved map[string]string) ([]*unstructured.Unstructured, error) {
	skip := map[string]bool{}
	for from, to := range moved {
		skip[from], skip[to] = true, true
	}
	var out []*unstructured.Unstructured
	for _, gvk := range routeGVKs {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("list %s: %w", gvk.Kind, err)
		}
		for i := range list.Items {
			r := &list.Items[i]
			if skip[r.GetNamespace()] {
				continue
			}
			refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
			if slices.ContainsFunc(refs, func(ref any) bool {
				return slices.ContainsFunc(moves, func(mv gatewayMove) bool {
					rm, _ := ref.(map[string]any)
					return mv.matches(r.GetNamespace(), rm)
				})
			}) {
				r.SetGroupVersionKind(gvk)
				out = append(out, r)
			}
		}
	}
	return out, nil
}

func (m *Migrator) patchParents(ctx context.Context, r *unstructured.Unstructured, refs []any) error {
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"parentRefs": refs}})
	if err != nil {
		return err
	}
	if err := m.cp.Patch(ctx, r, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
		return fmt.Errorf("%s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}
	return nil
}

// addParents attaches a route to the new gateway too.
func (m *Migrator) addParents(ctx context.Context, r *unstructured.Unstructured, moves []gatewayMove) error {
	refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
	out := slices.Clone(refs)
	for _, ref := range refs {
		rm, _ := ref.(map[string]any)
		for _, mv := range moves {
			if !mv.matches(r.GetNamespace(), rm) {
				continue
			}
			next := runtimeDeepCopy(rm).(map[string]any)
			next["namespace"] = mv.to
			if !slices.ContainsFunc(out, func(o any) bool { return equalValues(o, next) }) {
				out = append(out, next)
			}
		}
	}
	if len(out) == len(refs) {
		return nil
	}
	m.printf("attaching %s %s/%s to the new gateways", r.GetKind(), r.GetNamespace(), r.GetName())
	return m.patchParents(ctx, r, out)
}

// dropOldParents detaches a route from the deleted gateways.
func (m *Migrator) dropOldParents(ctx context.Context, r *unstructured.Unstructured, moves []gatewayMove) error {
	if err := m.cp.Get(ctx, client.ObjectKeyFromObject(r), r); err != nil {
		return client.IgnoreNotFound(err)
	}
	refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
	out := slices.DeleteFunc(slices.Clone(refs), func(ref any) bool {
		rm, _ := ref.(map[string]any)
		return slices.ContainsFunc(moves, func(mv gatewayMove) bool { return mv.matches(r.GetNamespace(), rm) })
	})
	if len(out) == len(refs) {
		return nil
	}
	if release := r.GetAnnotations()[helmReleaseName]; release != "" {
		m.printf("%s %s/%s belongs to release %s/%s: set its gateway namespace in the release's values before it is upgraded",
			r.GetKind(), r.GetNamespace(), r.GetName(), r.GetAnnotations()[helmReleaseNamespace], release)
	}
	return m.patchParents(ctx, r, out)
}

func (m *Migrator) waitAccepted(ctx context.Context, r *unstructured.Unstructured, moves []gatewayMove) error {
	what := fmt.Sprintf("the new gateways to accept %s %s/%s", r.GetKind(), r.GetNamespace(), r.GetName())
	return m.wait(ctx, what, func(ctx context.Context) (bool, error) {
		cur := &unstructured.Unstructured{}
		cur.SetGroupVersionKind(r.GroupVersionKind())
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(r), cur); err != nil {
			return false, err
		}
		refs, _, _ := unstructured.NestedSlice(cur.Object, "spec", "parentRefs")
		parents, _, _ := unstructured.NestedSlice(cur.Object, "status", "parents")
		for _, ref := range refs {
			rm, _ := ref.(map[string]any)
			for _, mv := range moves {
				if !mv.matches(cur.GetNamespace(), rm) {
					continue
				}
				if !slices.ContainsFunc(parents, func(p any) bool { return parentAccepted(p, mv.to, mv.name) }) {
					return false, nil
				}
			}
		}
		return true, nil
	})
}

func parentAccepted(p any, ns, name string) bool {
	pm, _ := p.(map[string]any)
	ref, _ := pm["parentRef"].(map[string]any)
	if ref["namespace"] != ns || ref["name"] != name {
		return false
	}
	conditions, _ := pm["conditions"].([]any)
	return hasTrueCondition(conditions, "Accepted")
}

func hasTrueCondition(conditions []any, typ string) bool {
	return slices.ContainsFunc(conditions, func(c any) bool {
		cm, _ := c.(map[string]any)
		return cm["type"] == typ && cm["status"] == "True"
	})
}

func (m *Migrator) waitProgrammed(ctx context.Context, ns, name string) error {
	// Programmed can be true before the load balancer has an address, e.g. while another
	// Service still holds the ports, so an address is awaited too.
	return m.wait(ctx, "gateway "+ns+"/"+name+" to be programmed with an address", func(ctx context.Context) (bool, error) {
		gw := &unstructured.Unstructured{}
		gw.SetGroupVersionKind(gatewayGVK)
		if err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, gw); err != nil {
			return false, err
		}
		conditions, _, _ := unstructured.NestedSlice(gw.Object, "status", "conditions")
		addresses, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
		return hasTrueCondition(conditions, "Programmed") && len(addresses) > 0, nil
	})
}

func (m *Migrator) gatewayAddresses(ctx context.Context, ns, name string) string {
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, gw); err != nil {
		return err.Error()
	}
	addresses, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
	var out []string
	for _, a := range addresses {
		if am, ok := a.(map[string]any); ok {
			out = append(out, fmt.Sprint(am["value"]))
		}
	}
	if len(out) == 0 {
		return "no address yet"
	}
	return strings.Join(out, ", ")
}

// repointPlanes moves the gateway namespaces of the planes and environments to the relocated
// ones.
func (m *Migrator) repointPlanes(ctx context.Context, moved map[string]string) error {
	for _, kind := range []string{"ClusterDataPlane", "DataPlane", "Environment"} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			return fmt.Errorf("list %s: %w", kind, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			gateway, ok, _ := unstructured.NestedMap(obj.Object, "spec", "gateway")
			if !ok {
				continue
			}
			changed := false
			for _, dir := range []string{"ingress", "egress"} {
				for _, vis := range []string{"external", "internal"} {
					ns, ok, _ := unstructured.NestedString(gateway, dir, vis, "namespace")
					if to := moved[ns]; ok && to != "" {
						_ = unstructured.SetNestedField(gateway, to, dir, vis, "namespace")
						changed = true
					}
				}
			}
			if !changed {
				continue
			}
			body, err := json.Marshal(map[string]any{"spec": map[string]any{"gateway": gateway}})
			if err != nil {
				return err
			}
			m.printf("pointing %s %s at the new gateways", kind, objectKey(obj))
			if err := m.cp.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
				return fmt.Errorf("%s %s: %w", kind, objectKey(obj), err)
			}
		}
	}
	return nil
}
