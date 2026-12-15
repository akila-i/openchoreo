// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"fmt"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller/renderedrelease"
	oclabels "github.com/openchoreo/openchoreo/internal/labels"
)

// immutableSelectorKinds are the kinds whose spec.selector cannot change.
var immutableSelectorKinds = map[schema.GroupKind]bool{
	{Group: "apps", Kind: "Deployment"}:  true,
	{Group: "apps", Kind: "StatefulSet"}: true,
	{Group: "apps", Kind: "DaemonSet"}:   true,
	{Group: "apps", Kind: "ReplicaSet"}:  true,
}

func selectorDiffers(live, desired *unstructured.Unstructured) bool {
	a, _, _ := unstructured.NestedFieldNoCopy(live.Object, "spec", "selector")
	b, _, _ := unstructured.NestedFieldNoCopy(desired.Object, "spec", "selector")
	return !reflect.DeepEqual(normalize(a), normalize(b))
}

// normalize turns the numbers of a decoded object into int64, so that objects decoded by
// different decoders compare equal.
func normalize(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = normalize(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = normalize(val)
		}
		return out
	default:
		if n, ok := asInt64(v); ok {
			return n
		}
		return v
	}
}

// keptReplicas returns the replicas of a live workload when the desired object leaves them
// unset.
func keptReplicas(live, desired *unstructured.Unstructured) (int64, bool) {
	if _, set, _ := unstructured.NestedFieldNoCopy(desired.Object, "spec", "replicas"); set {
		return 0, false
	}
	v, set, _ := unstructured.NestedFieldNoCopy(live.Object, "spec", "replicas")
	if !set {
		return 0, false
	}
	return asInt64(v)
}

// releaseSettled reports whether the objects of a release on its plane are as the release
// renders them in its current phase, and its workloads rolled out. It says why when they
// are not.
func (m *Migrator) releaseSettled(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease) (bool, string, error) {
	return m.releaseState(ctx, rr, true)
}

// releaseApplied reports whether the objects of a release on its plane are as the release
// renders them in its current phase, whether or not its workloads finished rolling out.
func (m *Migrator) releaseApplied(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease) (bool, string, error) {
	return m.releaseState(ctx, rr, false)
}

func (m *Migrator) releaseState(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, rollout bool) (bool, string, error) {
	if rr.Spec.Mode == openchoreov1alpha1.RenderedReleaseModeObserve {
		return true, "", nil
	}
	planeClient, _, err := m.releaseClient(ctx, rr)
	if err != nil {
		return false, "", err
	}
	desired, err := renderedrelease.DesiredResources(rr)
	if err != nil {
		return false, "", err
	}
	for _, want := range desired {
		desc := want.GetKind() + " " + objectKey(want)
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(want.GroupVersionKind())
		if err := planeClient.Get(ctx, client.ObjectKeyFromObject(want), live); err != nil {
			if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
				return false, desc + " does not exist", nil
			}
			return false, "", fmt.Errorf("%s: %w", desc, err)
		}
		if !renderedrelease.OwnedBy(live, rr) {
			continue
		}
		if !carriesLabels(live.GetLabels(), want.GetLabels()) {
			return false, desc + " does not carry the labels of the phase", nil
		}
		if !immutableSelectorKinds[want.GroupVersionKind().GroupKind()] {
			continue
		}
		if selectorDiffers(live, want) {
			return false, desc + " has the selector of another phase", nil
		}
		wantTemplate, _, _ := unstructured.NestedStringMap(want.Object, "spec", "template", "metadata", "labels")
		liveTemplate, _, _ := unstructured.NestedStringMap(live.Object, "spec", "template", "metadata", "labels")
		if !containsLabels(liveTemplate, wantTemplate) || hasStaleLegacyKeys(liveTemplate, wantTemplate) {
			return false, desc + " has the pod template of another phase", nil
		}
		if reason := rolloutPending(live); rollout && reason != "" {
			return false, desc + ": " + reason, nil
		}
	}
	return true, "", nil
}

// carriesLabels is containsLabels for the labels of an object. Until the OpenRiti controller
// first applies an object, its tracking labels are only under the openchoreo.dev keys.
func carriesLabels(have, want map[string]string) bool {
	for k, v := range want {
		if renderedrelease.IsTrackingLabel(k) && oclabels.Get(have, k) == v {
			continue
		}
		if have[k] != v {
			return false
		}
	}
	return true
}

// hasStaleLegacyKeys reports whether have carries an openchoreo.dev key that want does not, as
// the pod template of a workload not yet moved to the native phase does.
func hasStaleLegacyKeys(have, want map[string]string) bool {
	for k := range have {
		if _, ok := want[k]; !ok && oclabels.IsLegacy(k) {
			return true
		}
	}
	return false
}

func containsLabels(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// rolloutPending says why a workload has not rolled out, or returns "" when it has.
func rolloutPending(obj *unstructured.Unstructured) string {
	num := func(fields ...string) int64 {
		v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, fields...)
		n, _ := asInt64(v)
		return n
	}
	if num("status", "observedGeneration") < obj.GetGeneration() {
		return "the controller has not observed the latest generation"
	}
	replicas := int64(1)
	if v, set, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "replicas"); set {
		replicas, _ = asInt64(v)
	}
	switch obj.GetKind() {
	case "Deployment":
		if num("status", "updatedReplicas") < replicas || num("status", "availableReplicas") < replicas ||
			num("status", "replicas") > replicas {
			return fmt.Sprintf("%d of %d replicas updated and available", num("status", "updatedReplicas"), replicas)
		}
	case "StatefulSet":
		current, _, _ := unstructured.NestedString(obj.Object, "status", "currentRevision")
		update, _, _ := unstructured.NestedString(obj.Object, "status", "updateRevision")
		if num("status", "updatedReplicas") < replicas || num("status", "readyReplicas") < replicas ||
			update != "" && current != update {
			return fmt.Sprintf("%d of %d replicas updated and ready", num("status", "updatedReplicas"), replicas)
		}
	case "DaemonSet":
		desired := num("status", "desiredNumberScheduled")
		if num("status", "updatedNumberScheduled") < desired || num("status", "numberAvailable") < desired {
			return fmt.Sprintf("%d of %d pods updated and available", num("status", "updatedNumberScheduled"), desired)
		}
	case "ReplicaSet":
		if num("status", "availableReplicas") < replicas {
			return fmt.Sprintf("%d of %d replicas available", num("status", "availableReplicas"), replicas)
		}
	}
	return ""
}

// historyKinds are the kinds of the history each workload kind keeps of its pod templates.
var historyKinds = map[schema.GroupKind]schema.GroupVersionKind{
	{Group: "apps", Kind: "Deployment"}:  {Group: "apps", Version: "v1", Kind: "ReplicaSet"},
	{Group: "apps", Kind: "StatefulSet"}: {Group: "apps", Version: "v1", Kind: "ControllerRevision"},
	{Group: "apps", Kind: "DaemonSet"}:   {Group: "apps", Version: "v1", Kind: "ControllerRevision"},
}

// historyOf returns the history objects a workload controls.
func historyOf(ctx context.Context, planeClient client.Client, workload *unstructured.Unstructured) ([]unstructured.Unstructured, error) {
	gvk, ok := historyKinds[workload.GroupVersionKind().GroupKind()]
	if !ok {
		return nil, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := planeClient.List(ctx, list, client.InNamespace(workload.GetNamespace())); err != nil {
		return nil, fmt.Errorf("list %s: %w", gvk.Kind, err)
	}
	var out []unstructured.Unstructured
	for _, item := range list.Items {
		for _, ref := range item.GetOwnerReferences() {
			if ref.UID == workload.GetUID() && ref.Controller != nil && *ref.Controller {
				out = append(out, item)
				break
			}
		}
	}
	return out, nil
}

// leftBehind reports whether a history object of a recreated workload is one the new selector
// does not select and that runs no pods, so nothing adopts it and removing it stops nothing.
func leftBehind(item *unstructured.Unstructured, selector labels.Selector) bool {
	if item.GetKind() == "ControllerRevision" {
		return !selector.Matches(labels.Set(item.GetLabels()))
	}
	templateLabels, _, _ := unstructured.NestedStringMap(item.Object, "spec", "template", "metadata", "labels")
	if selector.Matches(labels.Set(templateLabels)) {
		return false
	}
	replicas, found, _ := unstructured.NestedInt64(item.Object, "spec", "replicas")
	running, _, _ := unstructured.NestedInt64(item.Object, "status", "replicas")
	return found && replicas == 0 && running == 0
}

// removeLeftBehind deletes the history of a recreated workload that its new selector leaves
// behind.
func removeLeftBehind(ctx context.Context, planeClient client.Client, history []unstructured.Unstructured, workload *unstructured.Unstructured) (int, error) {
	raw, found, err := unstructured.NestedMap(workload.Object, "spec", "selector")
	if err != nil || !found {
		return 0, err
	}
	ls := &metav1.LabelSelector{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, ls); err != nil {
		return 0, err
	}
	selector, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil {
		return 0, err
	}
	removed := 0
	for i := range history {
		item := &history[i]
		if !leftBehind(item, selector) {
			continue
		}
		uid := item.GetUID()
		if err := planeClient.Delete(ctx, item, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
			return removed, fmt.Errorf("delete %s %s: %w", item.GetKind(), objectKey(item), err)
		}
		removed++
	}
	return removed, nil
}
