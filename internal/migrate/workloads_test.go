// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var (
	legacyTemplate = map[string]string{"openchoreo.dev/component": "api"}
	hybridTemplate = map[string]string{"openchoreo.dev/component": "api", "openriti.dev/component": "api"}
)

func controlledBy(uid types.UID) []metav1.OwnerReference {
	return []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "api", UID: uid, Controller: ptr.To(true)}}
}

func replicaSet(name string, owner types.UID, replicas int32, template map[string]string) *appsv1.ReplicaSet {
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dp", Name: name, OwnerReferences: controlledBy(owner)},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: ptr.To(replicas),
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: template}},
		},
		Status: appsv1.ReplicaSetStatus{Replicas: replicas},
	}
}

func revision(name string, owner types.UID, template map[string]string) *appsv1.ControllerRevision {
	return &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dp", Name: name, Labels: template, OwnerReferences: controlledBy(owner)},
	}
}

func workload(kind string, uid types.UID) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"openriti.dev/component": "api"}}},
	}}
	obj.SetAPIVersion("apps/v1")
	obj.SetKind(kind)
	obj.SetNamespace("dp")
	obj.SetName("api")
	obj.SetUID(uid)
	return obj
}

func remaining(t *testing.T, c client.Client, list client.ObjectList) []string {
	t.Helper()
	require.NoError(t, c.List(context.Background(), list, client.InNamespace("dp")))
	var names []string
	switch l := list.(type) {
	case *appsv1.ReplicaSetList:
		for _, item := range l.Items {
			names = append(names, item.Name)
		}
	case *appsv1.ControllerRevisionList:
		for _, item := range l.Items {
			names = append(names, item.Name)
		}
	}
	return names
}

func TestRemoveLeftBehindReplicaSets(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(
		replicaSet("legacy-empty", "old", 0, legacyTemplate),
		replicaSet("legacy-running", "old", 1, legacyTemplate),
		replicaSet("hybrid-running", "old", 1, hybridTemplate),
		replicaSet("hybrid-empty", "old", 0, hybridTemplate),
		replicaSet("other-owner", "someone-else", 0, legacyTemplate),
	).Build()

	history, err := historyOf(ctx, c, workload("Deployment", "old"))
	require.NoError(t, err)
	assert.Len(t, history, 4)

	removed, err := removeLeftBehind(ctx, c, history, workload("Deployment", "new"))
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.ElementsMatch(t, []string{"legacy-running", "hybrid-running", "hybrid-empty", "other-owner"},
		remaining(t, c, &appsv1.ReplicaSetList{}))
}

func TestRemoveLeftBehindControllerRevisions(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(
		revision("legacy", "old", legacyTemplate),
		revision("hybrid", "old", hybridTemplate),
	).Build()

	history, err := historyOf(ctx, c, workload("StatefulSet", "old"))
	require.NoError(t, err)
	removed, err := removeLeftBehind(ctx, c, history, workload("StatefulSet", "new"))
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.Equal(t, []string{"hybrid"}, remaining(t, c, &appsv1.ControllerRevisionList{}))
}

func TestHistoryOfReplicaSetIsEmpty(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(Scheme()).Build()
	history, err := historyOf(context.Background(), c, workload("ReplicaSet", "old"))
	require.NoError(t, err)
	assert.Empty(t, history)
}

func TestCarriesLabels(t *testing.T) {
	want := map[string]string{"openriti.dev/managed-by": "renderedrelease-controller", "openriti.dev/component": "api"}
	assert.True(t, carriesLabels(map[string]string{
		"openchoreo.dev/managed-by": "renderedrelease-controller",
		"openriti.dev/component":    "api",
	}, want), "a tracking label OpenChoreo set")
	assert.False(t, carriesLabels(map[string]string{
		"openriti.dev/managed-by":  "renderedrelease-controller",
		"openchoreo.dev/component": "api",
	}, want), "a label of another phase")
}

func TestHasStaleLegacyKeys(t *testing.T) {
	native := map[string]string{"openriti.dev/component": "api"}
	assert.True(t, hasStaleLegacyKeys(hybridTemplate, native))
	assert.False(t, hasStaleLegacyKeys(native, native))
	assert.False(t, hasStaleLegacyKeys(hybridTemplate, hybridTemplate))
	assert.False(t, hasStaleLegacyKeys(map[string]string{"app": "api", "openriti.dev/component": "api"}, native))
}
