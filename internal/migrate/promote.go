// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller/renderedrelease"
	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// AnnotationRetrigger is set on a RenderedRelease to make its controller apply it again.
const AnnotationRetrigger = "openriti.dev/migrate-retrigger"

// PromoteOptions selects the bindings to move and the phase to move them to.
type PromoteOptions struct {
	Phase       labelphase.Phase
	Namespace   string
	Project     string
	Environment string
	Component   string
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

// selectBindings returns the bindings the options select, project bindings first.
func (m *Migrator) selectBindings(ctx context.Context, opts PromoteOptions) ([]binding, error) {
	var out []binding
	for _, kind := range bindingKinds {
		if opts.Component != "" && kind != "ReleaseBinding" {
			continue
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(kind + "List"))
		var listOpts []client.ListOption
		if opts.Namespace != "" {
			listOpts = append(listOpts, client.InNamespace(opts.Namespace))
		}
		if err := m.cp.List(ctx, list, listOpts...); err != nil {
			return nil, fmt.Errorf("list %s: %w", kind, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			if obj.GetDeletionTimestamp() != nil {
				continue
			}
			project, _, _ := unstructured.NestedString(obj.Object, "spec", "owner", "projectName")
			environment, _, _ := unstructured.NestedString(obj.Object, "spec", "environment")
			component, _, _ := unstructured.NestedString(obj.Object, "spec", "owner", "componentName")
			if opts.Project != "" && project != opts.Project ||
				opts.Environment != "" && environment != opts.Environment ||
				opts.Component != "" && component != opts.Component {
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

// Promote moves the selected bindings to a label migration phase. Moving between hybrid and
// new changes the selectors of workloads, which Kubernetes does not allow; for those the
// workload is deleted with its pods orphaned and created again, and adopts them.
func (m *Migrator) Promote(ctx context.Context, opts PromoteOptions) error {
	bindings, err := m.selectBindings(ctx, opts)
	if err != nil {
		return err
	}
	if len(bindings) == 0 {
		m.printf("no bindings selected")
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
		if from == labelphase.Legacy && opts.Phase != labelphase.Legacy && rr.Spec.TargetPlane == targetPlaneObservability {
			problem, err := m.checkAlertRuleCRD(ctx, rr)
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

// promoteStep labels a binding and its releases with the phase, and recreates the workloads
// whose selector it changes.
func (m *Migrator) promoteStep(ctx context.Context, s promoteStep, phase labelphase.Phase) error {
	if s.from == phase && releasesInPhase(s.releases, phase) {
		m.printf("%s is in phase %s", s.binding, phase)
		return nil
	}
	m.printf("%s: %s -> %s", s.binding, s.from, phase)
	if m.opts.DryRun {
		return nil
	}
	if err := m.setPhase(ctx, s.binding.obj, phase); err != nil {
		return fmt.Errorf("%s: %w", s.binding, err)
	}
	for _, rr := range s.releases {
		if err := m.setPhase(ctx, rr, phase); err != nil {
			return fmt.Errorf("RenderedRelease %s: %w", objectKey(rr), err)
		}
		if !selectorsChange(s.from, phase) || rr.Spec.TargetPlane == targetPlaneObservability {
			continue
		}
		if err := m.recreateWorkloads(ctx, rr, phase); err != nil {
			return fmt.Errorf("RenderedRelease %s: %w", objectKey(rr), err)
		}
		if err := m.retrigger(ctx, rr); err != nil {
			return fmt.Errorf("RenderedRelease %s: %w", objectKey(rr), err)
		}
	}
	return nil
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
	rank := map[labelphase.Phase]int{labelphase.Legacy: 0, labelphase.Hybrid: 1, labelphase.New: 2}
	d := rank[a] - rank[b]
	if d < 0 {
		d = -d
	}
	return d
}

func between(a, b labelphase.Phase) labelphase.Phase {
	if a != labelphase.Hybrid && b != labelphase.Hybrid {
		return labelphase.Hybrid
	}
	return b
}

// selectorsChange reports whether moving between two phases changes the keys selectors use.
func selectorsChange(from, to labelphase.Phase) bool {
	return (from == labelphase.New) != (to == labelphase.New)
}

func releasesInPhase(releases []*openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) bool {
	for _, rr := range releases {
		if labelphase.Of(rr) != phase {
			return false
		}
	}
	return true
}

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

func (m *Migrator) retrigger(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease) error {
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{AnnotationRetrigger: time.Now().UTC().Format(time.RFC3339Nano)},
	}})
	if err != nil {
		return err
	}
	return m.cp.Patch(ctx, rr, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager))
}

// recreateWorkloads deletes, with their pods orphaned, the workloads of a release whose
// selector the phase changes, and applies them as the release would, so that they adopt the
// pods again.
func (m *Migrator) recreateWorkloads(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, phase labelphase.Phase) error {
	if rr.Spec.Mode == openchoreov1alpha1.RenderedReleaseModeObserve {
		return nil
	}
	planeClient, planeKey, err := m.releaseClient(ctx, rr)
	if err != nil {
		return err
	}
	phased := rr.DeepCopy()
	if phased.Labels == nil {
		phased.Labels = map[string]string{}
	}
	phased.Labels[labels.LabelKeyLabelMigrationPhase] = string(phase)
	desired, err := renderedrelease.DesiredResources(phased)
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
		objLabels[labels.LabelKeyClaimed] = labels.Get(live.GetLabels(), labels.LabelKeyClaimed)
		objLabels[labels.Legacy(labels.LabelKeyClaimed)] = labels.Get(live.GetLabels(), labels.LabelKeyClaimed)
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
// openriti.dev alert rules, which the release applies once it leaves the legacy phase.
func (m *Migrator) checkAlertRuleCRD(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease) (string, error) {
	planeClient, key, err := m.releaseClient(ctx, rr)
	if err != nil {
		return "", err
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind("ObservabilityAlertRuleList"))
	if err := planeClient.List(ctx, list, client.Limit(1)); err != nil {
		if apimeta.IsNoMatchError(err) {
			return fmt.Sprintf("observability plane %s has no openriti.dev ObservabilityAlertRule CRD; upgrade it first", key), nil
		}
		return "", fmt.Errorf("observability plane %s: %w", key, err)
	}
	return "", nil
}
