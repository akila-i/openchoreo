// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labelphase"
)

const phaseLabel = "openriti.dev/label-migration-phase"

func phasedRelease(phase labelphase.Phase) *openchoreov1alpha1.RenderedRelease {
	return &openchoreov1alpha1.RenderedRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "api-dev", Namespace: "default", Labels: map[string]string{phaseLabel: string(phase)}},
		Spec:       openchoreov1alpha1.RenderedReleaseSpec{TargetPlane: openchoreov1alpha1.TargetPlaneDataPlane},
	}
}

func phasedBinding(t *testing.T, c client.Client, phase labelphase.Phase) binding {
	t.Helper()
	rb := &openchoreov1alpha1.ReleaseBinding{ObjectMeta: metav1.ObjectMeta{Name: "api-dev", Namespace: "default", Labels: map[string]string{phaseLabel: string(phase)}}}
	require.NoError(t, c.Create(context.Background(), rb))
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(rb)
	require.NoError(t, err)
	obj := &unstructured.Unstructured{Object: content}
	obj.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind("ReleaseBinding"))
	return binding{kind: "ReleaseBinding", obj: obj}
}

func phaseOf(t *testing.T, c client.Client, obj client.Object) string {
	t.Helper()
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))
	return obj.GetLabels()[phaseLabel]
}

func TestPromoteStepLabelsOnlyTheBinding(t *testing.T) {
	rr := phasedRelease(labelphase.Legacy)
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(rr).Build()
	b := phasedBinding(t, c, labelphase.Legacy)

	step := promoteStep{binding: b, from: labelphase.Legacy, releases: []*openchoreov1alpha1.RenderedRelease{rr}}
	require.NoError(t, testMigrator(c).promoteStep(context.Background(), step, labelphase.Hybrid))

	assert.Equal(t, "hybrid", phaseOf(t, c, &openchoreov1alpha1.ReleaseBinding{ObjectMeta: metav1.ObjectMeta{Name: "api-dev", Namespace: "default"}}))
	assert.Equal(t, "legacy", phaseOf(t, c, &openchoreov1alpha1.RenderedRelease{ObjectMeta: metav1.ObjectMeta{Name: "api-dev", Namespace: "default"}}),
		"the binding controller renders the release")
}

func TestPromoteStepToNewWaitsForTheRender(t *testing.T) {
	rr := phasedRelease(labelphase.Hybrid)
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(rr).Build()
	b := phasedBinding(t, c, labelphase.Hybrid)

	step := promoteStep{binding: b, from: labelphase.Hybrid, releases: []*openchoreov1alpha1.RenderedRelease{rr}}
	err := testMigrator(c).promoteStep(context.Background(), step, labelphase.New)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "run promote again")
	assert.Equal(t, "new", phaseOf(t, c, &openchoreov1alpha1.ReleaseBinding{ObjectMeta: metav1.ObjectMeta{Name: "api-dev", Namespace: "default"}}))
}

func TestWaitRendered(t *testing.T) {
	rr := phasedRelease(labelphase.New)
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(rr).Build()
	got, err := testMigrator(c).waitRendered(context.Background(), rr, labelphase.New)
	require.NoError(t, err)
	assert.Equal(t, "api-dev", got.Name)
}
