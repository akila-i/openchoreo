// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller/observabilityalertrule"
	"github.com/openchoreo/openchoreo/internal/controller/renderedrelease"
	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// PromoteOptions selects the bindings to move and the phase to move them to.
type PromoteOptions struct {
	Scope
	// Phase is the phase to move to. A binding can move back as well as forward.
	Phase labelphase.Phase
	// Wait waits until every release of the bindings applied the phase and its workloads
	// rolled out.
	Wait bool
	// Force moves bindings more than one phase, or before their releases settled.
	Force bool
}

// binding is a ReleaseBinding, EndpointReleaseBinding, ResourceReleaseBinding or
// ProjectReleaseBinding.
type binding struct {
	kind string
	obj  *unstructured.Unstructured
}

func (b binding) String() string { return b.kind + " " + objectKey(b.obj) }

// selectBindings returns the bindings a scope selects, project bindings first.
func (m *Migrator) selectBindings(ctx context.Context, scope Scope) ([]binding, error) {
	var out []binding
	for _, kind := range bindingKinds {
		if scope.Component != "" && kind != "ReleaseBinding" {
			continue
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(kind + "List"))
		var listOpts []client.ListOption
		if scope.Namespace != "" {
			listOpts = append(listOpts, client.InNamespace(scope.Namespace))
		}
		if err := m.cp.List(ctx, list, listOpts...); err != nil {
			return nil, fmt.Errorf("list %s: %w", kind, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			if obj.GetDeletionTimestamp() != nil || !scope.matches(kind, obj) {
				continue
			}
			out = append(out, binding{kind: kind, obj: obj})
		}
	}
	return out, nil
}

// releasesOf returns the RenderedReleases a binding controls.
func (m *Migrator) releasesOf(ctx context.Context, b binding) ([]*openchoreov1alpha1.RenderedRelease, error) {
	list := &openchoreov1alpha1.RenderedReleaseList{}
	if err := m.cp.List(ctx, list, client.InNamespace(b.obj.GetNamespace())); err != nil {
		return nil, fmt.Errorf("list RenderedReleases in %s: %w", b.obj.GetNamespace(), err)
	}
	var out []*openchoreov1alpha1.RenderedRelease
	for i := range list.Items {
		if ref := metav1.GetControllerOf(&list.Items[i]); ref != nil && ref.UID == b.obj.GetUID() {
			out = append(out, &list.Items[i])
		}
	}
	return out, nil
}

// promoteStep is one binding to move, with the phase it is in and its releases.
type promoteStep struct {
	binding  binding
	from     labelphase.Phase
	releases []*openchoreov1alpha1.RenderedRelease
}

// Promote moves the selected bindings to a label migration phase, forward or back. The binding
// controllers then render the releases of each binding in the phase. Moving between hybrid and
// new changes the selectors of workloads, which Kubernetes does not allow; for those the
// workload is deleted with its pods orphaned and created again from the release, and adopts
// them. A release is held while that happens, so that its controller does not create the
// workload first. Every phase but native needs an install that writes the openchoreo.dev keys,
// and native one that does not.
func (m *Migrator) Promote(ctx context.Context, opts PromoteOptions) error {
	legacyKeys, err := m.installLegacyKeys(ctx)
	if err != nil {
		return err
	}
	labels.SetLegacyKeys(legacyKeys)
	if !opts.Force && legacyKeys == (opts.Phase == labelphase.Native) {
		if legacyKeys {
			return fmt.Errorf("the controller manager runs with --%s: set global.legacyLabelKeys to false on every plane chart first", labels.LegacyKeysFlag)
		}
		return fmt.Errorf("the controller manager runs without --%s, which phase %s needs: set global.legacyLabelKeys on every plane chart", labels.LegacyKeysFlag, opts.Phase)
	}
	if opts.Phase == labelphase.Native && !opts.Force {
		problems, err := m.gatewayLabelProblems(ctx)
		if err != nil {
			return err
		}
		if len(problems) > 0 {
			return fmt.Errorf("cannot move to phase %s:\n  %s", opts.Phase, strings.Join(problems, "\n  "))
		}
	}
	bindings, err := m.selectBindings(ctx, opts.Scope)
	if err != nil {
		return err
	}
	if len(bindings) == 0 {
		m.printf("no bindings selected: %s", opts.Scope)
		return nil
	}
	steps, err := m.planPromotion(ctx, bindings, opts)
	if err != nil {
		return err
	}
	for _, s := range steps {
		if err := m.promoteStep(ctx, s, opts.Phase); err != nil {
			return err
		}
	}
	if !opts.Wait || m.opts.DryRun {
		return nil
	}
	for _, s := range steps {
		for _, rr := range s.releases {
			if err := m.waitSettled(ctx, rr, opts.Phase); err != nil {
				return err
			}
		}
	}
	return nil
}

// planPromotion returns a step for each binding, and fails when a binding cannot move.
func (m *Migrator) planPromotion(ctx context.Context, bindings []binding, opts PromoteOptions) ([]promoteStep, error) {
	var steps []promoteStep
	var problems []string
	for _, b := range bindings {
		from := labelphase.Of(b.obj)
		releases, err := m.releasesOf(ctx, b)
		if err != nil {
			return nil, err
		}
		if !opts.Force && phaseDistance(from, opts.Phase) > 1 {
			problems = append(problems, fmt.Sprintf("%s is in phase %s; move it to %s first", b, from, between(from, opts.Phase)))
			continue
		}
		found, err := m.promotionProblems(ctx, from, releases, opts)
		if err != nil {
			return nil, err
		}
		for _, p := range found {
			problems = append(problems, fmt.Sprintf("%s: %s", b, p))
		}
		steps = append(steps, promoteStep{binding: b, from: from, releases: releases})
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("cannot move to phase %s:\n  %s", opts.Phase, strings.Join(problems, "\n  "))
	}
	return steps, nil
}

// promotionProblems returns what stops the releases of a binding from moving.
func (m *Migrator) promotionProblems(ctx context.Context, from labelphase.Phase, releases []*openchoreov1alpha1.RenderedRelease, opts PromoteOptions) ([]string, error) {
	var problems []string
	for _, rr := range releases {
		if holder := heldBy(rr); holder != "" && holder != holderPromote {
			problems = append(problems, fmt.Sprintf("RenderedRelease %s is held by %s; finish it first", objectKey(rr), holder))
			continue
		}
		if rr.Spec.TargetPlane == targetPlaneObservability && (from == labelphase.Legacy) != (opts.Phase == labelphase.Legacy) {
			problem, err := m.checkAlertRuleCRD(ctx, rr, opts.Phase)
			if err != nil {
				return nil, err
			}
			if problem != "" {
				problems = append(problems, problem)
			}
		}
		if opts.Force || from == opts.Phase || !selectorsChange(from, opts.Phase) {
			continue
		}
		settled, reason, err := m.releaseSettled(ctx, rr)
		if err != nil {
			return nil, err
		}
		if !settled {
			problems = append(problems, fmt.Sprintf("RenderedRelease %s has not settled in phase %s: %s", objectKey(rr), from, reason))
		}
	}
	return problems, nil
}

// promoteStep labels a binding with the phase; its controller then renders its releases in the
// phase. A release whose workloads the phase recreates, or whose alert rules it hands back, is
// held from before the binding is labeled until promote has recreated them from the release as
// rendered in the phase, so that the RenderedRelease controller does not create them first. A
// binding already in the phase finishes a move to it that stopped partway.
func (m *Migrator) promoteStep(ctx context.Context, s promoteStep, phase labelphase.Phase) error {
	inPhase := s.from == phase && releasesInPhase(s.releases, phase)
	if inPhase {
		m.printf("%s is in phase %s", s.binding, phase)
	} else {
		m.printf("%s: %s -> %s", s.binding, s.from, phase)
	}
	if m.opts.DryRun {
		return nil
	}
	for _, rr := range s.releases {
		if needsHold(rr, phase) {
			if err := m.hold(ctx, rr, holderPromote); err != nil {
				return err
			}
		}
	}
	if !inPhase {
		if err := m.setPhase(ctx, s.binding.obj, phase); err != nil {
			return fmt.Errorf("%s: %w", s.binding, err)
		}
	}
	for _, rr := range s.releases {
		if heldBy(rr) != holderPromote {
			continue
		}
		if err := m.moveRelease(ctx, rr, phase); err != nil {
			return fmt.Errorf("RenderedRelease %s: %w", objectKey(rr), err)
		}
	}
	return nil
}

// waitRendered waits until the binding of a release rendered it in the phase, and returns it,
// or nil when the release was deleted meanwhile.
func (m *Migrator) waitRendered(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) (*openchoreov1alpha1.RenderedRelease, error) {
	key := client.ObjectKeyFromObject(rr)
	fresh := &openchoreov1alpha1.RenderedRelease{}
	gone := false
	err := m.wait(ctx, "RenderedRelease "+key.String()+" to be rendered in phase "+string(phase), func(ctx context.Context) (bool, error) {
		if err := m.cp.Get(ctx, key, fresh); err != nil {
			gone = apierrors.IsNotFound(err)
			return gone, client.IgnoreNotFound(err)
		}
		return labelphase.Of(fresh) == phase, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w; the release stays held: once its binding renders it, run promote again", err)
	}
	if gone {
		return nil, nil
	}
	return fresh, nil
}

// needsHold reports whether a release is held while it moves to the phase: its workloads are
// recreated, its alert rules handed back, or an earlier run of promote held it and stopped.
func needsHold(rr *openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) bool {
	from := labelphase.Of(rr)
	if heldBy(rr) == holderPromote {
		return true
	}
	if from == phase {
		return false
	}
	if rr.Spec.TargetPlane == targetPlaneObservability {
		return phase == labelphase.Legacy
	}
	return selectorsChange(from, phase)
}

// moveRelease finishes the move of a release promote holds: once the binding rendered it in
// the phase, it recreates the release's workloads, or hands back its alert rules, and lifts
// the hold.
func (m *Migrator) moveRelease(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) error {
	rendered, err := m.waitRendered(ctx, rr, phase)
	if err != nil || rendered == nil {
		return err
	}
	if rendered.Spec.TargetPlane == targetPlaneObservability {
		if phase == labelphase.Legacy {
			if err := m.handBackAlertRules(ctx, rendered); err != nil {
				return err
			}
		}
	} else if err := m.recreateWorkloads(ctx, rendered, phase); err != nil {
		return err
	}
	return m.release(ctx, rendered, holderPromote)
}

// waitSettled waits until a release applied the phase and its workloads rolled out.
func (m *Migrator) waitSettled(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) error {
	key := client.ObjectKeyFromObject(rr)
	err := m.wait(ctx, "RenderedRelease "+key.String()+" to settle in phase "+string(phase), func(ctx context.Context) (bool, error) {
		fresh := &openchoreov1alpha1.RenderedRelease{}
		if err := m.cp.Get(ctx, key, fresh); err != nil {
			return false, err
		}
		if labelphase.Of(fresh) != phase {
			return false, nil
		}
		settled, _, err := m.releaseSettled(ctx, fresh)
		return settled, err
	})
	if err != nil {
		return err
	}
	m.printf("RenderedRelease %s settled in phase %s", key, phase)
	return nil
}

func phaseDistance(a, b labelphase.Phase) int {
	d := slices.Index(labelphase.Phases, a) - slices.Index(labelphase.Phases, b)
	if d < 0 {
		d = -d
	}
	return d
}

// between returns the phase next to a on the way to b.
func between(a, b labelphase.Phase) labelphase.Phase {
	i := slices.Index(labelphase.Phases, a)
	if slices.Index(labelphase.Phases, b) < i {
		return labelphase.Phases[i-1]
	}
	return labelphase.Phases[i+1]
}

// selectorsChange reports whether moving between two phases changes the keys selectors use.
func selectorsChange(from, to labelphase.Phase) bool {
	return newSelectors(from) != newSelectors(to)
}

func newSelectors(p labelphase.Phase) bool {
	return p == labelphase.New || p == labelphase.Native
}

// installLegacyKeys reports whether the relocated controller manager writes the openchoreo.dev
// keys.
func (m *Migrator) installLegacyKeys(ctx context.Context) (bool, error) {
	moved, err := m.relocatedNamespaces(ctx)
	if err != nil {
		return false, err
	}
	newCP := moved[m.opts.ControlPlaneNamespace]
	if newCP == "" {
		return false, fmt.Errorf("relocate the control plane first")
	}
	d := &appsv1.Deployment{}
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: newCP, Name: DefaultFreezeDeployments[0]}, d); err != nil {
		return false, fmt.Errorf("controller manager in %s: %w", newCP, err)
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name != managerContainer {
			continue
		}
		for _, arg := range c.Args {
			if arg == "--"+labels.LegacyKeysFlag || arg == "--"+labels.LegacyKeysFlag+"=true" {
				return true, nil
			}
		}
	}
	return false, nil
}

// releasesInPhase reports whether every release is in the phase, with no move of promote's
// left to finish.
func releasesInPhase(releases []*openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) bool {
	for _, rr := range releases {
		if labelphase.Of(rr) != phase || heldBy(rr) == holderPromote {
			return false
		}
	}
	return true
}

// setPhase labels a binding with the phase.
func (m *Migrator) setPhase(ctx context.Context, obj client.Object, phase labelphase.Phase) error {
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"labels": map[string]string{labels.LabelKeyLabelMigrationPhase: string(phase)},
	}})
	if err != nil {
		return err
	}
	if err := m.cp.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
		return fmt.Errorf("set phase %s: %w", phase, err)
	}
	l := obj.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	l[labels.LabelKeyLabelMigrationPhase] = string(phase)
	obj.SetLabels(l)
	return nil
}

// recreateWorkloads deletes, with their pods orphaned, the workloads of a release rendered in a
// phase whose selector differs from the live one, and applies them as the release would, so
// that they adopt the pods again.
func (m *Migrator) recreateWorkloads(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) error {
	if rr.Spec.Mode == openchoreov1alpha1.RenderedReleaseModeObserve {
		return nil
	}
	planeClient, planeKey, err := m.releaseClient(ctx, rr)
	if err != nil {
		return err
	}
	desired, err := renderedrelease.DesiredResources(rr)
	if err != nil {
		return err
	}
	for _, obj := range desired {
		if !immutableSelectorKinds[obj.GroupVersionKind().GroupKind()] {
			continue
		}
		recreated, removed, err := m.recreate(ctx, planeClient, rr, obj)
		if recreated {
			m.printf("  recreated %s %s on %s with the %s selector", obj.GetKind(), objectKey(obj), planeKey, phase)
		}
		if removed > 0 {
			m.printf("  removed %d %s objects of it that the new selector leaves behind",
				removed, historyKinds[obj.GroupVersionKind().GroupKind()].Kind)
		}
		if err != nil {
			return fmt.Errorf("%s %s on %s: %w", obj.GetKind(), objectKey(obj), planeKey, err)
		}
	}
	return nil
}

// recreate replaces a live workload whose selector differs from the desired one. The live
// object is deleted with its dependents orphaned; the desired object is applied as the
// release's own, so the release keeps owning it.
func (m *Migrator) recreate(ctx context.Context, planeClient client.Client, rr *openchoreov1alpha1.RenderedRelease, desired *unstructured.Unstructured) (bool, int, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(desired.GroupVersionKind())
	if err := planeClient.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		if apierrors.IsNotFound(err) {
			return false, 0, nil
		}
		return false, 0, err
	}
	if !renderedrelease.OwnedBy(live, rr) || !selectorDiffers(live, desired) {
		return false, 0, nil
	}

	obj := desired.DeepCopy()
	if labels.Has(live.GetLabels(), labels.LabelKeyClaimed) {
		objLabels := obj.GetLabels()
		for k, v := range labels.WithLegacy(map[string]string{labels.LabelKeyClaimed: labels.Get(live.GetLabels(), labels.LabelKeyClaimed)}) {
			objLabels[k] = v
		}
		obj.SetLabels(objLabels)
	}

	history, err := historyOf(ctx, planeClient, live)
	if err != nil {
		return false, 0, err
	}

	uid := live.GetUID()
	if err := planeClient.Delete(ctx, live, client.Preconditions{UID: &uid}, client.PropagationPolicy(metav1.DeletePropagationOrphan)); err != nil && !apierrors.IsNotFound(err) {
		return false, 0, fmt.Errorf("delete with orphaned dependents: %w", err)
	}
	err = m.wait(ctx, "the old "+desired.GetKind()+" to be deleted", func(ctx context.Context) (bool, error) {
		current := &unstructured.Unstructured{}
		current.SetGroupVersionKind(desired.GroupVersionKind())
		err := planeClient.Get(ctx, client.ObjectKeyFromObject(desired), current)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return err == nil && current.GetUID() != uid, err
	})
	if err != nil {
		return false, 0, err
	}

	if replicas, ok := keptReplicas(live, obj); ok {
		// The release does not set the replicas, so something else does, such as an
		// autoscaler. The copy starts from the live count, written by the migration.
		seed := obj.DeepCopy()
		if err := unstructured.SetNestedField(seed.Object, replicas, "spec", "replicas"); err != nil {
			return false, 0, err
		}
		if err := planeClient.Create(ctx, seed, client.FieldOwner(FieldManager)); err != nil {
			return false, 0, fmt.Errorf("create: %w", err)
		}
	}
	if err := planeClient.Patch(ctx, obj, client.Apply, client.FieldOwner(renderedrelease.ControllerName), client.ForceOwnership); err != nil {
		return false, 0, fmt.Errorf("apply: %w", err)
	}
	removed, err := removeLeftBehind(ctx, planeClient, history, obj)
	return true, removed, err
}

// checkAlertRuleCRD reports a problem when the observability plane of a release cannot hold
// the alert rules the release applies in the phase: openriti.dev rules outside the legacy
// phase, openchoreo.dev ones in it.
func (m *Migrator) checkAlertRuleCRD(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) (string, error) {
	planeClient, key, err := m.releaseClient(ctx, rr)
	if err != nil {
		return "", err
	}
	gv := openchoreov1alpha1.GroupVersion
	remedy := "upgrade it first"
	if phase == labelphase.Legacy {
		gv = openchoreov1alpha1.LegacyGroupVersion
		remedy = "cleanup --planes removed it, so the binding cannot move back"
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gv.WithKind("ObservabilityAlertRuleList"))
	if err := planeClient.List(ctx, list, client.Limit(1)); err != nil {
		if apimeta.IsNoMatchError(err) {
			return fmt.Sprintf("observability plane %s has no %s ObservabilityAlertRule CRD; %s", key, gv.Group, remedy), nil
		}
		return "", fmt.Errorf("observability plane %s: %w", key, err)
	}
	return "", nil
}

// handBackAlertRules prepares a held release that moves back to the legacy phase, where it
// applies openchoreo.dev alert rules in place of its openriti.dev ones. The openriti.dev rules
// are marked to leave their backend rules when the release removes them, since the
// openchoreo.dev rules of the same names take those over. The openchoreo.dev rules that are
// still terminating from the move out of legacy are removed, so that the release creates
// them again.
func (m *Migrator) handBackAlertRules(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease) error {
	planeClient, key, err := m.releaseClient(ctx, rr)
	if err != nil {
		return err
	}
	uid := string(labels.EffectiveUID(rr))

	keep, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{observabilityalertrule.AnnotationKeepBackendRule: ""},
	}})
	if err != nil {
		return err
	}
	current := &unstructured.UnstructuredList{}
	current.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind("ObservabilityAlertRuleList"))
	if err := planeClient.List(ctx, current, client.MatchingLabels{labels.SelectorKey(labels.LabelKeyRenderedReleaseUID): uid}); err != nil &&
		!apimeta.IsNoMatchError(err) {
		return fmt.Errorf("list alert rules on %s: %w", key, err)
	}
	for i := range current.Items {
		rule := &current.Items[i]
		if _, ok := rule.GetAnnotations()[observabilityalertrule.AnnotationKeepBackendRule]; ok {
			continue
		}
		if err := planeClient.Patch(ctx, rule, client.RawPatch(types.MergePatchType, keep), client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("alert rule %s on %s: %w", objectKey(rule), key, err)
		}
	}

	legacy := &unstructured.UnstructuredList{}
	legacy.SetGroupVersionKind(openchoreov1alpha1.LegacyGroupVersion.WithKind("ObservabilityAlertRuleList"))
	if err := planeClient.List(ctx, legacy, client.MatchingLabels{labels.Legacy(labels.LabelKeyRenderedReleaseUID): uid}); err != nil {
		return fmt.Errorf("list openchoreo.dev alert rules on %s: %w", key, err)
	}
	for i := range legacy.Items {
		rule := &legacy.Items[i]
		if rule.GetDeletionTimestamp() == nil {
			continue
		}
		if err := m.removeLegacyObject(ctx, planeClient, rule); err != nil {
			return fmt.Errorf("openchoreo.dev alert rule %s on %s: %w", objectKey(rule), key, err)
		}
	}
	if n := len(current.Items); n > 0 {
		m.printf("  handed %d alert rules on %s back to the openchoreo.dev group", n, key)
	}
	return nil
}
