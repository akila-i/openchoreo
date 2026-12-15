// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"encoding/json"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller"
	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/labels"
	"github.com/openchoreo/openchoreo/internal/legacyinput"
)

// phasedKinds are the kinds that carry the label migration phase: bindings, whose phase decides
// how their objects are rendered, and the releases they render. Copies start in the legacy phase.
var phasedKinds = map[string]bool{
	"ReleaseBinding":         true,
	"EndpointReleaseBinding": true,
	"ResourceReleaseBinding": true,
	"ProjectReleaseBinding":  true,
	"RenderedRelease":        true,
}

// annotationLastApplied holds the configuration kubectl apply last wrote, which kubectl
// compares the next apply against.
const annotationLastApplied = "kubectl.kubernetes.io/last-applied-configuration"

// bindingKinds are the kinds the promote command moves between phases.
var bindingKinds = []string{"ProjectReleaseBinding", "ResourceReleaseBinding", "EndpointReleaseBinding", "ReleaseBinding"}

// translate returns the openriti.dev copy of an openchoreo.dev object: the same name, spec
// and status, with every openchoreo.dev label, annotation and finalizer key in its openriti.dev
// form, and the old UID in the legacy-uid annotation. Owner references are left out, since the
// owners get new UIDs; copy sets them once every owner exists.
func translate(old *unstructured.Unstructured) *unstructured.Unstructured {
	gvk := old.GroupVersionKind()
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	for k, v := range old.Object {
		if k == "metadata" {
			continue
		}
		obj.Object[k] = runtimeDeepCopy(v)
	}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: openchoreov1alpha1.GroupVersion.Group, Version: gvk.Version, Kind: gvk.Kind})
	if gvk.Kind == "RenderedRelease" {
		renderRestart(obj, old.GetAnnotations()[labels.Legacy(controller.AnnotationKeyRestartedAt)])
	}
	obj.SetName(old.GetName())
	obj.SetNamespace(old.GetNamespace())

	objLabels := labels.ToCanonical(old.GetLabels())
	if phasedKinds[gvk.Kind] {
		if objLabels == nil {
			objLabels = map[string]string{}
		}
		if _, ok := objLabels[labels.LabelKeyLabelMigrationPhase]; !ok {
			objLabels[labels.LabelKeyLabelMigrationPhase] = string(labelphase.Legacy)
		}
	}
	if len(objLabels) > 0 {
		obj.SetLabels(objLabels)
	}

	annotations := labels.ToCanonical(old.GetAnnotations())
	if annotations == nil {
		annotations = map[string]string{}
	}
	if _, ok := annotations[labels.AnnotationKeyLegacyUID]; !ok {
		annotations[labels.AnnotationKeyLegacyUID] = string(old.GetUID())
	}
	if applied, ok := annotations[annotationLastApplied]; ok {
		annotations[annotationLastApplied] = translateLastApplied(applied)
	}
	obj.SetAnnotations(annotations)

	var finalizers []string
	for _, f := range old.GetFinalizers() {
		if !strings.Contains(f, "/") {
			// Kubernetes' own finalizers, such as orphan, belong to the old object's deletion.
			continue
		}
		finalizers = append(finalizers, labels.Canonical(f))
	}
	if len(finalizers) > 0 {
		obj.SetFinalizers(finalizers)
	}
	return obj
}

// renderRestart writes the restart of an OpenChoreo release into the pod templates of its
// Deployments, where OpenChoreo applied it: the release now applies its objects as they are.
func renderRestart(release *unstructured.Unstructured, restartedAt string) {
	if restartedAt == "" {
		return
	}
	spec, _ := release.Object["spec"].(map[string]any)
	resources, _ := spec["resources"].([]any)
	for _, r := range resources {
		manifest, _ := r.(map[string]any)
		obj, ok := manifest["object"].(map[string]any)
		if !ok {
			continue
		}
		// OpenChoreo failed to apply an object whose annotations it could not set, so it is
		// left as it is.
		_ = controller.InjectRestartedAt(obj, labels.Legacy(controller.AnnotationKeyRestartedAt), restartedAt)
	}
}

// translateOwnerRefs returns the owner references of an old object, pointed at the copies of
// openchoreo.dev owners. It reports the openchoreo.dev owners that have no copy.
func translateOwnerRefs(old *unstructured.Unstructured, copies map[types.UID]types.UID) ([]metav1.OwnerReference, []string) {
	var refs []metav1.OwnerReference
	var missing []string
	for _, ref := range old.GetOwnerReferences() {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil || gv.Group != openchoreov1alpha1.LegacyGroupVersion.Group {
			refs = append(refs, ref)
			continue
		}
		newUID, ok := copies[ref.UID]
		if !ok {
			missing = append(missing, ref.Kind+"/"+ref.Name)
			continue
		}
		ref.APIVersion = openchoreov1alpha1.GroupVersion.Group + "/" + gv.Version
		ref.UID = newUID
		refs = append(refs, ref)
	}
	return refs, missing
}

// rebaseObservedGenerations rewrites the status fields that record the metadata.generation an
// observation was made at. A copy starts at generation 1: an observation of the old object's
// current generation is one of the copy's, and an older one is of none.
func rebaseObservedGenerations(status map[string]any, oldGeneration, newGeneration int64) {
	rebase := func(m map[string]any) {
		v, ok := m["observedGeneration"]
		if !ok {
			return
		}
		if g, ok := asInt64(v); ok && g == oldGeneration {
			m["observedGeneration"] = newGeneration
		} else {
			m["observedGeneration"] = int64(0)
		}
	}
	rebase(status)
	conditions, _ := status["conditions"].([]any)
	for _, c := range conditions {
		if m, ok := c.(map[string]any); ok {
			rebase(m)
		}
	}
}

// translateLastApplied returns the openriti.dev form of the configuration kubectl apply last
// wrote, so that the next apply of an openriti.dev manifest compares against it.
func translateLastApplied(applied string) string {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(applied), &cfg); err != nil {
		return applied
	}
	legacyinput.Translate(cfg)
	out, err := json.Marshal(cfg)
	if err != nil {
		return applied
	}
	return string(out)
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}

func runtimeDeepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = runtimeDeepCopy(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = runtimeDeepCopy(val)
		}
		return out
	default:
		return t
	}
}
