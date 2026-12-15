// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// labelBootstrap marks the objects the control plane chart creates, such as the default roles.
const labelBootstrap = "openchoreo.io/bootstrap"

// RollbackOptions tunes Rollback.
type RollbackOptions struct {
	// Force rolls back although objects were created through OpenRiti since the switch, which
	// are deleted, or releases are not applied in the legacy phase, which OpenChoreo applies
	// again.
	Force bool
}

// Rollback goes back to OpenChoreo after the control plane switched to OpenRiti, as long as
// every binding is in the legacy phase and no environment routes through a new gateway: the
// planes then hold what OpenChoreo applied. It stops the OpenRiti control plane, moves each
// relocated namespace back, the control plane last, with its volumes, releases, node ports and
// gateways, removes the openriti.dev copies, and unfreezes the OpenChoreo control plane.
func (m *Migrator) Rollback(ctx context.Context, opts RollbackOptions) error {
	moved, err := m.relocatedNamespaces(ctx)
	if err != nil {
		return err
	}
	problems, warnings, err := m.rollbackProblems(ctx, moved, opts.Force)
	if err != nil {
		return err
	}
	for _, w := range warnings {
		m.printf("warning: %s", w)
	}
	if len(problems) > 0 {
		return fmt.Errorf("cannot roll back:\n  %s", strings.Join(problems, "\n  "))
	}
	froms := make([]string, 0, len(moved))
	for from := range moved {
		froms = append(froms, from)
	}
	sort.Slice(froms, func(i, j int) bool {
		if (froms[i] == m.opts.ControlPlaneNamespace) != (froms[j] == m.opts.ControlPlaneNamespace) {
			return froms[j] == m.opts.ControlPlaneNamespace
		}
		return froms[i] < froms[j]
	})
	for _, from := range froms {
		m.printf("moving %s back to %s", moved[from], from)
	}
	if m.opts.DryRun {
		return nil
	}

	if newCP := moved[m.opts.ControlPlaneNamespace]; newCP != "" {
		if err := m.stopDeployments(ctx, newCP, []string{DefaultFreezeDeployments[0], "openriti-api"}); err != nil {
			return err
		}
	}
	gone := map[string]bool{}
	for _, to := range moved {
		gone[to] = true
	}
	for _, from := range froms {
		if err := m.moveBack(ctx, from, moved[from], gone); err != nil {
			return fmt.Errorf("move %s back to %s: %w", moved[from], from, err)
		}
	}
	if err := m.restoreParentRefs(ctx); err != nil {
		return err
	}
	if err := m.removeCopies(ctx); err != nil {
		return err
	}
	for _, from := range froms {
		m.printf("deleting namespace %s", moved[from])
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: moved[from]}}
		if err := client.IgnoreNotFound(m.cp.Delete(ctx, ns)); err != nil {
			return err
		}
	}
	if err := m.Unfreeze(ctx, DefaultFreezeDeployments); err != nil {
		return err
	}
	m.printf("rolled back to OpenChoreo; the openriti.dev CRDs stay installed and hold nothing")
	return nil
}

// rollbackProblems returns what stops a rollback, and what a rollback loses.
func (m *Migrator) rollbackProblems(ctx context.Context, moved map[string]string, force bool) ([]string, []string, error) {
	if on, err := m.installLegacyKeys(ctx); err == nil {
		labels.SetLegacyKeys(on)
	}
	var f findings
	frozen, err := m.frozen(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !frozen {
		f.problems = append(f.problems, "the OpenChoreo control plane is not frozen: either it was never migrated, "+
			"or cleanup removed it")
	}
	for _, check := range []func(context.Context, *findings, map[string]string, bool) error{
		m.phaseProblems, m.gatewayProblems, m.copyProblems,
	} {
		if err := check(ctx, &f, moved, force); err != nil {
			return nil, nil, err
		}
	}
	sort.Strings(f.problems)
	sort.Strings(f.warnings)
	return f.problems, f.warnings, nil
}

// findings collects what stops a rollback, and what a rollback loses.
type findings struct {
	problems, warnings []string
}

// phaseProblems finds the bindings out of the legacy phase, and the releases held or not
// applied in it.
func (m *Migrator) phaseProblems(ctx context.Context, f *findings, _ map[string]string, force bool) error {
	bindings, err := m.selectBindings(ctx, Scope{})
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if phase := labelphase.Of(b.obj); phase != labelphase.Legacy {
			f.problems = append(f.problems, fmt.Sprintf("%s is in phase %s; move it back with promote --phase legacy", b, phase))
		}
	}
	releases := &openchoreov1alpha1.RenderedReleaseList{}
	if err := m.cp.List(ctx, releases); err != nil {
		return err
	}
	for i := range releases.Items {
		rr := &releases.Items[i]
		if holder := heldBy(rr); holder != "" {
			f.problems = append(f.problems, fmt.Sprintf("RenderedRelease %s is held by %s; finish it first", objectKey(rr), holder))
			continue
		}
		problem, err := m.legacyApplied(ctx, rr)
		if err != nil {
			return err
		}
		switch {
		case problem == "":
		case force:
			f.warnings = append(f.warnings, problem+"; OpenChoreo applies it again")
		default:
			f.problems = append(f.problems, problem+"; run promote --phase legacy --wait, or pass --force to let OpenChoreo apply it again")
		}
	}
	return nil
}

// gatewayProblems finds the environments and data planes that route through new gateways.
func (m *Migrator) gatewayProblems(ctx context.Context, f *findings, moved map[string]string, _ bool) error {
	newNamespaces := map[string]bool{}
	for _, to := range moved {
		newNamespaces[to] = true
	}
	envs := &openchoreov1alpha1.EnvironmentList{}
	if err := m.cp.List(ctx, envs); err != nil {
		return err
	}
	for i := range envs.Items {
		env := &envs.Items[i]
		for _, slot := range gatewaySlots {
			if ep := slot.get(&env.Spec.Gateway); ep != nil && newNamespaces[ep.Namespace] {
				f.problems = append(f.problems, fmt.Sprintf("environment %s routes through %s/%s; move it back with "+
					"gateways --environment %s -n %s --revert", objectKey(env), ep.Namespace, ep.Name, env.Name, env.Namespace))
				break
			}
		}
	}
	planes, err := m.planeGateways(ctx)
	if err != nil {
		return err
	}
	for gw := range planes {
		ns, _, _ := strings.Cut(gw, "/")
		if newNamespaces[ns] && !envGateway(envs, gw) {
			f.problems = append(f.problems, fmt.Sprintf("a data plane routes through %s: gateways deleted the old "+
				"data-plane gateways, so the migration can no longer roll back", gw))
		}
	}
	return nil
}

// copyProblems finds the openriti.dev objects created through OpenRiti, which have no
// OpenChoreo object, and the copies changed through it.
func (m *Migrator) copyProblems(ctx context.Context, f *findings, _ map[string]string, force bool) error {
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}
	for _, kind := range kinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind.newGVK().GroupVersion().WithKind(kind.Kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			return fmt.Errorf("list %s: %w", kind.Plural, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			desc := kind.Kind + " " + objectKey(obj)
			switch {
			case obj.GetAnnotations()[labels.AnnotationKeyLegacyUID] == "" && obj.GetLabels()[labelBootstrap] == "true":
				f.warnings = append(f.warnings, desc+" was created by the OpenRiti control plane chart; it is deleted")
			case obj.GetAnnotations()[labels.AnnotationKeyLegacyUID] == "":
				msg := desc + " was created through OpenRiti and has no OpenChoreo object"
				if force {
					f.warnings = append(f.warnings, msg+"; it is deleted")
				} else {
					f.problems = append(f.problems, msg+"; delete it, or pass --force to delete it with the rollback")
				}
			case obj.GetGeneration() > 1:
				f.warnings = append(f.warnings, desc+" was changed through OpenRiti; OpenChoreo goes on from the object as it was")
			}
		}
	}
	return nil
}

// legacyApplied returns a problem when a release is not rendered and applied in the legacy
// phase, as OpenChoreo applied it, or "" when it is.
func (m *Migrator) legacyApplied(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease) (string, error) {
	if phase := labelphase.Of(rr); phase != labelphase.Legacy {
		return fmt.Sprintf("RenderedRelease %s is rendered in phase %s, not legacy", objectKey(rr), phase), nil
	}
	applied, reason, err := m.releaseApplied(ctx, rr)
	if err != nil {
		return "", fmt.Errorf("RenderedRelease %s: %w", objectKey(rr), err)
	}
	if !applied {
		return fmt.Sprintf("RenderedRelease %s is not applied in the legacy phase: %s", objectKey(rr), reason), nil
	}
	return "", nil
}

// envGateway reports whether an environment names the gateway NAMESPACE/NAME.
func envGateway(envs *openchoreov1alpha1.EnvironmentList, gw string) bool {
	for i := range envs.Items {
		for _, slot := range gatewaySlots {
			if ep := slot.get(&envs.Items[i].Spec.Gateway); ep != nil && ep.Namespace+"/"+ep.Name == gw {
				return true
			}
		}
	}
	return false
}

// stopDeployments scales Deployments of a namespace to zero and waits for their pods to go.
func (m *Migrator) stopDeployments(ctx context.Context, ns string, names []string) error {
	var stopped []client.Object
	for _, name := range names {
		d := &appsv1.Deployment{}
		if err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, d); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if err := m.scaleToZero(ctx, d, &d.Spec.Replicas); err != nil {
			return err
		}
		stopped = append(stopped, d)
	}
	return m.waitStopped(ctx, stopped)
}

// moveBack moves a relocated namespace back: it uninstalls the releases of the new namespace,
// carries the volumes back to their claims, installs the releases the relocation moved out of
// the old namespace, restores its node ports and gateways, and starts its workloads again.
// gone holds the new namespaces, whose gateway proxies are not restarted.
func (m *Migrator) moveBack(ctx context.Context, from, to string, gone map[string]bool) error {
	helm := m.helm()
	recorded, err := m.loadMoves(ctx, from, rollbackConfigMap)
	if err != nil {
		return err
	}
	carried, err := m.carriedVolumes(ctx, from)
	if err != nil {
		return err
	}
	for i := range carried {
		if err := m.retainVolume(ctx, carried[i].Name); err != nil {
			return err
		}
	}

	installed, err := helm.releases(ctx, to)
	if err != nil {
		return err
	}
	for _, r := range installed {
		if i := moveIndex(recorded, r.Name); i >= 0 && recorded[i].Adopt {
			mv := recorded[i]
			mv.Release = r
			mv.Values = mv.Original
			if err := m.adoptRelease(ctx, helm, mv, from); err != nil {
				return err
			}
			continue
		}
		m.printf("uninstalling release %s from %s", r.Name, to)
		if err := helm.uninstall(ctx, r); err != nil {
			return err
		}
	}
	if err := m.waitNoPodsIn(ctx, to); err != nil {
		return err
	}

	for i := range carried {
		if err := m.carryBack(ctx, &carried[i]); err != nil {
			return err
		}
	}
	reinstalledGateway := false
	for _, mv := range recorded {
		if mv.Adopt {
			continue
		}
		existing, err := helm.releases(ctx, from)
		if err != nil {
			return err
		}
		if moveIndex(asMoves(existing), mv.Release.Name) >= 0 {
			continue
		}
		m.printf("installing release %s (%s %s) in %s", mv.Release.Name, mv.Release.Chart, mv.Release.Version, from)
		values := mv.Original
		if values == nil {
			values = map[string]any{}
		}
		if err := helm.install(ctx, mv.Release.Name, mv.Ref, mv.Release.Version, from, values); err != nil {
			return err
		}
		reinstalledGateway = reinstalledGateway || mv.Release.Chart == "kgateway"
	}
	if err := m.restoreNodePorts(ctx, from); err != nil {
		return err
	}
	if err := m.restoreGateways(ctx, from); err != nil {
		return err
	}
	if err := m.startWorkloads(ctx, from); err != nil {
		return err
	}
	if reinstalledGateway {
		if err := m.restartGatewayProxies(ctx, gone); err != nil {
			return err
		}
	}
	for _, name := range []string{rollbackConfigMap, gatewaysConfigMap} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: from, Name: name}}
		if err := client.IgnoreNotFound(m.cp.Delete(ctx, cm)); err != nil {
			return err
		}
	}
	return nil
}

func moveIndex(moves []moduleMove, name string) int {
	for i, mv := range moves {
		if mv.Release.Name == name {
			return i
		}
	}
	return -1
}

func asMoves(releases []helmRelease) []moduleMove {
	out := make([]moduleMove, len(releases))
	for i, r := range releases {
		out[i] = moduleMove{Release: r}
	}
	return out
}

// carriedVolumes returns the volumes carried out of a namespace.
func (m *Migrator) carriedVolumes(ctx context.Context, from string) ([]corev1.PersistentVolume, error) {
	list := &corev1.PersistentVolumeList{}
	if err := m.cp.List(ctx, list); err != nil {
		return nil, err
	}
	var out []corev1.PersistentVolume
	for _, pv := range list.Items {
		claim, err := originalClaim(&pv)
		if err != nil {
			return nil, err
		}
		if claim != nil && claim.Namespace == from {
			out = append(out, pv)
		}
	}
	return out, nil
}

func originalClaim(pv *corev1.PersistentVolume) (*corev1.PersistentVolumeClaim, error) {
	data, ok := pv.Annotations[annotationOriginalClaim]
	if !ok {
		return nil, nil
	}
	claim := &corev1.PersistentVolumeClaim{}
	if err := json.Unmarshal([]byte(data), claim); err != nil {
		return nil, fmt.Errorf("volume %s: annotation %s: %w", pv.Name, annotationOriginalClaim, err)
	}
	return claim, nil
}

// carryBack binds a carried volume to the claim it was carried from, created again, once the
// claim it was carried to is gone. The volume forgets where it came from.
func (m *Migrator) carryBack(ctx context.Context, pv *corev1.PersistentVolume) error {
	claim, err := originalClaim(pv)
	if err != nil {
		return err
	}
	if ref := pv.Spec.ClaimRef; ref != nil && ref.Namespace != claim.Namespace {
		current := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name}}
		if err := client.IgnoreNotFound(m.cp.Delete(ctx, current)); err != nil {
			return fmt.Errorf("delete claim %s/%s: %w", ref.Namespace, ref.Name, err)
		}
		if err := m.wait(ctx, "claim "+ref.Namespace+"/"+ref.Name+" to be deleted", func(ctx context.Context) (bool, error) {
			err := m.cp.Get(ctx, client.ObjectKeyFromObject(current), &corev1.PersistentVolumeClaim{})
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		}); err != nil {
			return err
		}
	}
	claim.Spec.VolumeName = pv.Name
	m.printf("carrying volume %s back to claim %s/%s", pv.Name, claim.Namespace, claim.Name)
	if err := m.cp.Create(ctx, claim, client.FieldOwner(FieldManager)); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create claim %s/%s: %w", claim.Namespace, claim.Name, err)
		}
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
			return err
		}
	}
	if err := m.bindVolume(ctx, pv.Name, claim); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{annotationOriginalClaim: nil},
	}})
	if err != nil {
		return err
	}
	return m.cp.Patch(ctx, pv, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager))
}

// waitNoPodsIn waits until a namespace runs no pods, so that its volumes are free.
func (m *Migrator) waitNoPodsIn(ctx context.Context, ns string) error {
	return m.wait(ctx, "the pods of "+ns+" to stop", func(ctx context.Context) (bool, error) {
		pods := &corev1.PodList{}
		if err := m.cp.List(ctx, pods, client.InNamespace(ns)); err != nil {
			return false, err
		}
		for _, p := range pods.Items {
			if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
				return false, nil
			}
		}
		return true, nil
	})
}

// restoreNodePorts gives the Services of a namespace back the node ports relocate released.
func (m *Migrator) restoreNodePorts(ctx context.Context, ns string) error {
	services := &corev1.ServiceList{}
	if err := m.cp.List(ctx, services, client.InNamespace(ns)); err != nil {
		return err
	}
	for i := range services.Items {
		svc := &services.Items[i]
		data, ok := svc.Annotations[annotationService]
		if !ok {
			continue
		}
		var recorded releasedService
		if err := json.Unmarshal([]byte(data), &recorded); err != nil {
			return fmt.Errorf("service %s/%s: annotation %s: %w", svc.Namespace, svc.Name, annotationService, err)
		}
		m.printf("restoring the node ports of service %s/%s", svc.Namespace, svc.Name)
		patch := client.MergeFrom(svc.DeepCopy())
		delete(svc.Annotations, annotationService)
		svc.Spec.Type = recorded.Type
		svc.Spec.ExternalTrafficPolicy = recorded.ExternalTrafficPolicy
		for j := range svc.Spec.Ports {
			for _, p := range recorded.Ports {
				if p.Port == svc.Spec.Ports[j].Port && p.Protocol == svc.Spec.Ports[j].Protocol {
					svc.Spec.Ports[j].NodePort = p.NodePort
				}
			}
		}
		if err := m.cp.Patch(ctx, svc, patch, client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("service %s/%s: %w", svc.Namespace, svc.Name, err)
		}
	}
	return nil
}

// restoreGateways creates again the gateways that gateways deleted in a namespace.
func (m *Migrator) restoreGateways(ctx context.Context, ns string) error {
	cm := &corev1.ConfigMap{}
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: gatewaysConfigMap}, cm); err != nil {
		return client.IgnoreNotFound(err)
	}
	names := make([]string, 0, len(cm.Data))
	for name := range cm.Data {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		gw := &unstructured.Unstructured{}
		if err := json.Unmarshal([]byte(cm.Data[name]), &gw.Object); err != nil {
			return fmt.Errorf("configmap %s/%s: %s: %w", ns, gatewaysConfigMap, name, err)
		}
		m.printf("creating gateway %s/%s again", ns, name)
		if err := m.cp.Create(ctx, gw, client.FieldOwner(FieldManager)); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("gateway %s/%s: %w", ns, name, err)
		}
	}
	for _, name := range names {
		if err := m.waitProgrammed(ctx, ns, name); err != nil {
			return err
		}
	}
	return nil
}

// startWorkloads scales back the Deployments and StatefulSets of a namespace that relocate or
// register stopped. The control plane Deployments that freeze stopped are left to unfreeze.
func (m *Migrator) startWorkloads(ctx context.Context, ns string) error {
	frozen := map[string]bool{}
	if ns == m.opts.ControlPlaneNamespace {
		for _, name := range DefaultFreezeDeployments {
			frozen[name] = true
		}
	}
	deployments := &appsv1.DeploymentList{}
	if err := m.cp.List(ctx, deployments, client.InNamespace(ns)); err != nil {
		return err
	}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if frozen[d.Name] {
			continue
		}
		if err := m.scaleBack(ctx, d, &d.Spec.Replicas); err != nil {
			return err
		}
	}
	sets := &appsv1.StatefulSetList{}
	if err := m.cp.List(ctx, sets, client.InNamespace(ns)); err != nil {
		return err
	}
	for i := range sets.Items {
		if err := m.scaleBack(ctx, &sets.Items[i], &sets.Items[i].Spec.Replicas); err != nil {
			return err
		}
	}
	return nil
}

// restoreParentRefs gives the routes that no release applies the parentRefs gateways recorded.
func (m *Migrator) restoreParentRefs(ctx context.Context) error {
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
			data, ok := r.GetAnnotations()[annotationParentRefs]
			if !ok {
				continue
			}
			var refs []any
			if err := json.Unmarshal([]byte(data), &refs); err != nil {
				return fmt.Errorf("%s %s: annotation %s: %w", gvk.Kind, objectKey(r), annotationParentRefs, err)
			}
			body, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"annotations": map[string]any{annotationParentRefs: nil}},
				"spec":     map[string]any{"parentRefs": refs},
			})
			if err != nil {
				return err
			}
			m.printf("restoring the parents of %s %s", gvk.Kind, objectKey(r))
			if err := m.cp.Patch(ctx, r, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
				return fmt.Errorf("%s %s: %w", gvk.Kind, objectKey(r), err)
			}
		}
	}
	return nil
}

// removeCopies points the owner references copy moved to the copies back at the openchoreo.dev
// objects, then deletes every openriti.dev object of the copied kinds, without acting on it.
func (m *Migrator) removeCopies(ctx context.Context) error {
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}
	back := map[types.UID]types.UID{}
	copies := map[string][]unstructured.Unstructured{}
	for _, kind := range kinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind.newGVK().GroupVersion().WithKind(kind.Kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			return fmt.Errorf("list %s: %w", kind.Plural, err)
		}
		copies[kind.Kind] = list.Items
		for _, obj := range list.Items {
			if legacy := obj.GetAnnotations()[labels.AnnotationKeyLegacyUID]; legacy != "" {
				back[obj.GetUID()] = types.UID(legacy)
			}
		}
	}
	if err := m.restoreCoreOwnerRefs(ctx, back); err != nil {
		return err
	}
	for _, kind := range kinds {
		for i := range copies[kind.Kind] {
			if err := m.removeLegacyObject(ctx, m.cp, &copies[kind.Kind][i]); err != nil {
				return fmt.Errorf("%s %s: %w", kind.Kind, objectKey(&copies[kind.Kind][i]), err)
			}
		}
		m.printf("removed %d %s", len(copies[kind.Kind]), kind.Plural+"."+openchoreov1alpha1.GroupVersion.Group)
	}
	return m.removeNewAlertRules(ctx)
}

// restoreCoreOwnerRefs points the owner references of core objects in control plane
// namespaces from openriti.dev copies back at the openchoreo.dev objects they copy.
func (m *Migrator) restoreCoreOwnerRefs(ctx context.Context, back map[types.UID]types.UID) error {
	namespaces, err := m.controlPlaneNamespaces(ctx)
	if err != nil {
		return err
	}
	for _, ns := range namespaces {
		for _, gvk := range coreOwnedKinds {
			list := &metav1.PartialObjectMetadataList{}
			list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
			if err := m.cp.List(ctx, list, client.InNamespace(ns.Name)); err != nil {
				return fmt.Errorf("list %s in %s: %w", gvk.Kind, ns.Name, err)
			}
			for i := range list.Items {
				item := &list.Items[i]
				refs, changed := restoredOwnerRefs(item.GetOwnerReferences(), back)
				if !changed {
					continue
				}
				item.SetGroupVersionKind(gvk)
				if err := m.patchOwnerRefs(ctx, item, refs, gvk.Kind+" "+objectKey(item)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// restoredOwnerRefs returns owner references with those to openriti.dev copies pointed at the
// objects they copy, and whether any changed.
func restoredOwnerRefs(refs []metav1.OwnerReference, back map[types.UID]types.UID) ([]metav1.OwnerReference, bool) {
	out := make([]metav1.OwnerReference, 0, len(refs))
	changed := false
	for _, ref := range refs {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		legacy, ok := back[ref.UID]
		if err == nil && gv.Group == openchoreov1alpha1.GroupVersion.Group && ok {
			ref.APIVersion = openchoreov1alpha1.LegacyGroupVersion.Group + "/" + gv.Version
			ref.UID = legacy
			changed = true
		}
		out = append(out, ref)
	}
	return out, changed
}

// removeNewAlertRules removes the openriti.dev alert rules left on the observability planes,
// such as those a move back to the legacy phase handed back, without acting on them: the
// openchoreo.dev rules own the backend rules again.
func (m *Migrator) removeNewAlertRules(ctx context.Context) error {
	clients := map[string]client.Client{"control plane cluster": m.cp}
	for key := range m.opts.Planes {
		c, err := m.planeClient(key)
		if err != nil {
			return err
		}
		clients[key] = c
	}
	for key, c := range clients {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind("ObservabilityAlertRuleList"))
		if err := c.List(ctx, list); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list alert rules on %s: %w", key, err)
		}
		for i := range list.Items {
			if err := m.removeLegacyObject(ctx, c, &list.Items[i]); err != nil {
				return fmt.Errorf("alert rule %s on %s: %w", objectKey(&list.Items[i]), key, err)
			}
		}
	}
	return nil
}
