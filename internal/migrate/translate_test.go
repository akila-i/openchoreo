// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

func legacyObject(kind, namespace, name string, uid types.UID) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "openchoreo.dev/v1alpha1",
		"kind":       kind,
		"metadata": map[string]any{
			"name":              name,
			"namespace":         namespace,
			"uid":               string(uid),
			"resourceVersion":   "42",
			"generation":        int64(3),
			"creationTimestamp": "2026-01-01T00:00:00Z",
			"managedFields":     []any{map[string]any{"manager": "manager", "operation": "Update", "apiVersion": "openchoreo.dev/v1alpha1", "fieldsType": "FieldsV1", "fieldsV1": map[string]any{}}},
		},
		"spec":   map[string]any{"owner": map[string]any{"projectName": "p"}},
		"status": map[string]any{"observedGeneration": int64(3)},
	}}
	return obj
}

func TestTranslate(t *testing.T) {
	old := legacyObject("ReleaseBinding", "default", "api-dev", "old-uid")
	old.SetLabels(map[string]string{"openchoreo.dev/project": "p", "team": "a"})
	old.SetAnnotations(map[string]string{
		"openchoreo.dev/display-name": "API",
		"kubectl.kubernetes.io/last-applied-configuration": `{"apiVersion":"openchoreo.dev/v1alpha1","kind":"ReleaseBinding",` +
			`"metadata":{"labels":{"openchoreo.dev/project":"p"},"name":"api-dev"}}`,
	})
	old.SetFinalizers([]string{"openchoreo.dev/releasebinding-cleanup", "orphan"})
	old.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "openchoreo.dev/v1alpha1", Kind: "Component", Name: "api", UID: "c-uid"}})

	got := translate(old)

	assert.Equal(t, "openriti.dev/v1alpha1", got.GetAPIVersion())
	assert.Equal(t, "ReleaseBinding", got.GetKind())
	assert.Equal(t, "default", got.GetNamespace())
	assert.Equal(t, "api-dev", got.GetName())
	assert.Equal(t, map[string]string{
		"openriti.dev/project":               "p",
		"team":                               "a",
		"openriti.dev/label-migration-phase": "legacy",
	}, got.GetLabels())
	assert.Equal(t, map[string]string{
		"openriti.dev/display-name": "API",
		"openriti.dev/legacy-uid":   "old-uid",
		"kubectl.kubernetes.io/last-applied-configuration": `{"apiVersion":"openriti.dev/v1alpha1","kind":"ReleaseBinding",` +
			`"metadata":{"labels":{"openriti.dev/project":"p"},"name":"api-dev"}}`,
	}, got.GetAnnotations())
	assert.Equal(t, []string{"openriti.dev/releasebinding-cleanup"}, got.GetFinalizers())
	assert.Empty(t, got.GetOwnerReferences(), "owners are set once their copies exist")
	assert.Empty(t, got.GetUID())
	assert.Empty(t, got.GetResourceVersion())
	assert.Empty(t, got.GetManagedFields())
	assert.Equal(t, old.Object["spec"], got.Object["spec"])

	got.Object["spec"].(map[string]any)["owner"].(map[string]any)["projectName"] = "changed"
	assert.Equal(t, "p", old.Object["spec"].(map[string]any)["owner"].(map[string]any)["projectName"], "the old object is not shared")
}

func TestTranslateKeepsPhaseAndUnphasedKinds(t *testing.T) {
	rb := legacyObject("ReleaseBinding", "default", "api-dev", "u1")
	rb.SetLabels(map[string]string{"openriti.dev/label-migration-phase": "hybrid"})
	assert.Equal(t, "hybrid", translate(rb).GetLabels()["openriti.dev/label-migration-phase"])

	comp := legacyObject("Component", "default", "api", "u2")
	assert.Empty(t, translate(comp).GetLabels(), "only bindings and releases have a phase")

	for _, kind := range []string{"RenderedRelease", "ProjectReleaseBinding", "EndpointReleaseBinding", "ResourceReleaseBinding"} {
		assert.Equal(t, "legacy", translate(legacyObject(kind, "default", "x", "u3")).GetLabels()["openriti.dev/label-migration-phase"], kind)
	}
}

func TestTranslateRendersRestart(t *testing.T) {
	old := legacyObject("RenderedRelease", "default", "api-dev", "u1")
	old.SetAnnotations(map[string]string{"openchoreo.dev/restartedAt": "t1"})
	old.Object["spec"] = map[string]any{"resources": []any{
		map[string]any{"id": "web", "object": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "web"}}},
		map[string]any{"id": "svc", "object": map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "web"}}},
	}}

	got := translate(old)

	resources := got.Object["spec"].(map[string]any)["resources"].([]any)
	web := resources[0].(map[string]any)["object"].(map[string]any)
	annotations, _, _ := unstructured.NestedStringMap(web, "spec", "template", "metadata", "annotations")
	assert.Equal(t, map[string]string{"openchoreo.dev/restartedAt": "t1"}, annotations, "OpenChoreo applied the restart there")
	assert.NotContains(t, resources[1].(map[string]any)["object"], "spec")
	oldWeb := old.Object["spec"].(map[string]any)["resources"].([]any)[0].(map[string]any)["object"].(map[string]any)
	assert.NotContains(t, oldWeb, "spec", "the old object is not shared")

	unrestarted := legacyObject("RenderedRelease", "default", "api-prod", "u2")
	unrestarted.Object["spec"] = map[string]any{"resources": []any{
		map[string]any{"id": "web", "object": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment"}},
	}}
	assert.Equal(t, unrestarted.Object["spec"], translate(unrestarted).Object["spec"])
}

func TestTranslateOwnerRefs(t *testing.T) {
	old := legacyObject("RenderedRelease", "default", "api-dev", "rr-uid")
	old.SetOwnerReferences([]metav1.OwnerReference{
		{APIVersion: "openchoreo.dev/v1alpha1", Kind: "ReleaseBinding", Name: "api-dev", UID: "rb-old", Controller: ptr.To(true)},
		{APIVersion: "openchoreo.dev/v1alpha1", Kind: "Project", Name: "gone", UID: "p-old"},
		{APIVersion: "v1", Kind: "ConfigMap", Name: "cm", UID: "cm-uid"},
	})
	refs, missing := translateOwnerRefs(old, map[types.UID]types.UID{"rb-old": "rb-new"})
	require.Len(t, refs, 2)
	assert.Equal(t, metav1.OwnerReference{APIVersion: "openriti.dev/v1alpha1", Kind: "ReleaseBinding", Name: "api-dev", UID: "rb-new", Controller: ptr.To(true)}, refs[0])
	assert.Equal(t, "v1", refs[1].APIVersion)
	assert.Equal(t, []string{"Project/gone"}, missing)
}

func TestRebaseObservedGenerations(t *testing.T) {
	status := map[string]any{
		"observedGeneration": int64(5),
		"conditions": []any{
			map[string]any{"type": "Ready", "observedGeneration": int64(5)},
			map[string]any{"type": "Old", "observedGeneration": int64(4)},
			map[string]any{"type": "None"},
		},
		"nested": map[string]any{"observedGeneration": int64(9)},
	}
	rebaseObservedGenerations(status, 5, 1)
	assert.Equal(t, int64(1), status["observedGeneration"])
	conditions := status["conditions"].([]any)
	assert.Equal(t, int64(1), conditions[0].(map[string]any)["observedGeneration"])
	assert.Equal(t, int64(0), conditions[1].(map[string]any)["observedGeneration"], "an older observation is of no generation of the copy")
	assert.NotContains(t, conditions[2].(map[string]any), "observedGeneration")
	assert.Equal(t, int64(9), status["nested"].(map[string]any)["observedGeneration"], "only the object's own observations are rebased")
}

func TestParsePlaneFlag(t *testing.T) {
	key, target, err := ParsePlaneFlag("ClusterDataPlane/default=/tmp/kc@k3d-dp")
	require.NoError(t, err)
	assert.Equal(t, "ClusterDataPlane/default", key)
	assert.Equal(t, PlaneTarget{Kubeconfig: "/tmp/kc", Context: "k3d-dp"}, target)

	_, target, err = ParsePlaneFlag("DataPlane/acme/eu=@eu")
	require.NoError(t, err)
	assert.Equal(t, PlaneTarget{Context: "eu"}, target)

	_, _, err = ParsePlaneFlag("DataPlane/acme/eu")
	assert.Error(t, err)
}

func TestPhaseSteps(t *testing.T) {
	assert.True(t, selectorsChange("hybrid", "new"))
	assert.True(t, selectorsChange("new", "hybrid"))
	assert.False(t, selectorsChange("legacy", "hybrid"))
	assert.Equal(t, 2, phaseDistance("legacy", "new"))
	assert.Equal(t, 1, phaseDistance("new", "hybrid"))
	assert.Equal(t, "hybrid", string(between("legacy", "new")))
}

func TestSelectorDiffersAndKeptReplicas(t *testing.T) {
	live := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"replicas": int64(3),
		"selector": map[string]any{"matchLabels": map[string]any{"openchoreo.dev/component-uid": "u"}},
	}}}
	desired := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"selector": map[string]any{"matchLabels": map[string]any{"openriti.dev/component-uid": "u"}},
	}}}
	assert.True(t, selectorDiffers(live, desired))
	assert.False(t, selectorDiffers(live, live))

	replicas, ok := keptReplicas(live, desired)
	assert.True(t, ok)
	assert.Equal(t, int64(3), replicas)

	desired.Object["spec"].(map[string]any)["replicas"] = int64(2)
	_, ok = keptReplicas(live, desired)
	assert.False(t, ok, "the release sets the replicas itself")
}

func TestRolloutPending(t *testing.T) {
	dep := &unstructured.Unstructured{Object: map[string]any{
		"kind":     "Deployment",
		"metadata": map[string]any{"generation": int64(2)},
		"spec":     map[string]any{"replicas": int64(2)},
		"status": map[string]any{
			"observedGeneration": int64(2), "replicas": int64(3), "updatedReplicas": int64(2), "availableReplicas": int64(2),
		},
	}}
	assert.NotEmpty(t, rolloutPending(dep), "an old pod is still there")
	dep.Object["status"].(map[string]any)["replicas"] = int64(2)
	assert.Empty(t, rolloutPending(dep))
	dep.Object["metadata"].(map[string]any)["generation"] = int64(3)
	assert.NotEmpty(t, rolloutPending(dep))
}

func TestFreezePolicy(t *testing.T) {
	policy, binding := freezePolicy()
	assert.Equal(t, FreezePolicyName, binding.Spec.PolicyName)
	rules := policy.Spec.MatchConstraints.ResourceRules
	require.Len(t, rules, 1)
	assert.Equal(t, []string{"openchoreo.dev"}, rules[0].APIGroups)
	assert.ElementsMatch(t, []string{"*/*"}, rules[0].Resources)
	excluded := policy.Spec.MatchConstraints.ExcludeResourceRules
	require.Len(t, excluded, 1)
	assert.Contains(t, excluded[0].Resources, "observabilityalertrules")
}
