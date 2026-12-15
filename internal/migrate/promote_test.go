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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller/observabilityalertrule"
	"github.com/openchoreo/openchoreo/internal/controller/renderedrelease"
	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/labels"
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

const bindingUID = types.UID("binding-uid")

// planesObjects are an environment whose data plane and observability plane are reached
// through the control plane's client.
func planesObjects() []client.Object {
	env := &openchoreov1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "development", Namespace: "default"}}
	env.Spec.DataPlaneRef = &openchoreov1alpha1.DataPlaneRef{Kind: "ClusterDataPlane", Name: "default"}
	cdp := &openchoreov1alpha1.ClusterDataPlane{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	cdp.Spec.ObservabilityPlaneRef = &openchoreov1alpha1.ClusterObservabilityPlaneRef{Kind: "ClusterObservabilityPlane", Name: "default"}
	cop := &openchoreov1alpha1.ClusterObservabilityPlane{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	newCP := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "openriti-control-plane", Annotations: map[string]string{annotationRelocatedFrom: "openchoreo-control-plane"},
	}}
	manager := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openriti-control-plane", Name: DefaultFreezeDeployments[0]},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: managerContainer, Args: []string{"--" + labels.LegacyKeysFlag}},
		}}}},
	}
	return []client.Object{env, cdp, cop, newCP, manager}
}

// renderOnLabel stands in for the binding controllers: when a binding's phase label changes, it
// renders the binding's releases in the phase.
func renderOnLabel(t *testing.T) interceptor.Funcs {
	return interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if err := c.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
		if u, ok := obj.(*unstructured.Unstructured); !ok || u.GetKind() != "ReleaseBinding" {
			return nil
		}
		releases := &openchoreov1alpha1.RenderedReleaseList{}
		require.NoError(t, c.List(ctx, releases, client.InNamespace(obj.GetNamespace())))
		for i := range releases.Items {
			rr := &releases.Items[i]
			if ref := metav1.GetControllerOf(rr); ref == nil || ref.UID != obj.GetUID() {
				continue
			}
			require.NoError(t, labelphase.Render(obj, rr))
			if err := c.Update(ctx, rr); err != nil {
				return err
			}
		}
		return nil
	}}
}

func releaseBinding(phase labelphase.Phase) *unstructured.Unstructured {
	b := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"owner":       map[string]any{"projectName": "app", "componentName": "api"},
		"environment": "development",
	}}}
	b.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind("ReleaseBinding"))
	b.SetNamespace("default")
	b.SetName("api-development")
	b.SetUID(bindingUID)
	b.SetLabels(map[string]string{labels.LabelKeyLabelMigrationPhase: string(phase)})
	return b
}

func boundRelease(name string, phase labelphase.Phase, targetPlane string, resources ...openchoreov1alpha1.RenderedManifest) *openchoreov1alpha1.RenderedRelease {
	rr := release(name, resources...)
	rr.UID = types.UID(name + "-uid")
	rr.Labels = map[string]string{labels.LabelKeyLabelMigrationPhase: string(phase)}
	rr.Spec.TargetPlane = targetPlane
	rr.Spec.Owner = openchoreov1alpha1.RenderedReleaseOwner{ProjectName: "app", ComponentName: "api"}
	rr.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: openchoreov1alpha1.GroupVersion.String(), Kind: "ReleaseBinding", Name: "api-development",
		UID: bindingUID, Controller: ptr.To(true),
	}}
	return rr
}

// deployment is a Deployment that leaves its replicas to an autoscaler.
func deployment() map[string]any {
	return map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "api", "namespace": routeNS},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"openriti.dev/component-uid": "c1"}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"openriti.dev/component-uid": "c1"}},
				"spec":     map[string]any{"containers": []any{map[string]any{"name": "api", "image": "api:1"}}},
			},
		},
	}
}

func TestPromoteHoldsReleaseWhileRecreating(t *testing.T) {
	ctx := context.Background()
	rr := boundRelease("api-development", labelphase.Hybrid, "", manifest(t, "deployment", deployment()))
	labels.SetLegacyKeys(true)
	require.NoError(t, labelphase.Render(releaseBinding(labelphase.Hybrid), rr))
	var heldDuringRecreate []string
	recordHold := func(ctx context.Context, c client.WithWatch, obj client.Object) {
		if _, ok := obj.(*appsv1.Deployment); !ok {
			if u, ok := obj.(*unstructured.Unstructured); !ok || u.GetKind() != "Deployment" {
				return
			}
		}
		current := &openchoreov1alpha1.RenderedRelease{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rr), current))
		heldDuringRecreate = append(heldDuringRecreate, heldBy(current))
	}
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithReturnManagedFields().
		WithObjects(append(planesObjects(), releaseBinding(labelphase.Hybrid), rr)...).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: renderOnLabel(t).Patch,
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				recordHold(ctx, c, obj)
				return c.Delete(ctx, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				recordHold(ctx, c, obj)
				return c.Create(ctx, obj, opts...)
			},
		}).Build()

	// The release's controller applied the Deployment in the hybrid phase, and an
	// autoscaler scaled it to three.
	desired, err := renderedrelease.DesiredResources(rr)
	require.NoError(t, err)
	live := desired[0]
	require.NoError(t, c.Patch(ctx, live, client.Apply, client.FieldOwner(renderedrelease.ControllerName), client.ForceOwnership))
	require.NoError(t, unstructured.SetNestedField(live.Object, int64(3), "spec", "replicas"))
	require.NoError(t, c.Update(ctx, live))

	m := testMigrator(c)
	require.NoError(t, m.Promote(ctx, PromoteOptions{Phase: labelphase.New, Force: true}))

	assert.Equal(t, []string{holderPromote, holderPromote}, heldDuringRecreate,
		"the release is held while its Deployment is deleted and created again")
	after := getRelease(t, c)
	assert.Equal(t, labelphase.New, labelphase.Of(after))
	assert.Empty(t, heldBy(after), "the hold is lifted")

	recreated := &appsv1.Deployment{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: routeNS, Name: "api"}, recreated))
	assert.Equal(t, map[string]string{"openriti.dev/component-uid": "c1"}, recreated.Spec.Selector.MatchLabels)
	assert.Equal(t, int32(3), ptr.Deref(recreated.Spec.Replicas, 0), "the autoscaler's replicas are kept")
}

func TestPromoteFinishesHeldRelease(t *testing.T) {
	ctx := context.Background()
	// An earlier run labeled the release and stopped before it lifted its hold.
	rr := boundRelease("api-development", labelphase.New, "", manifest(t, "deployment", deployment()))
	rr.Annotations = map[string]string{renderedrelease.HoldAnnotation: holderPromote}
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithInterceptorFuncs(renderOnLabel(t)).
		WithObjects(append(planesObjects(), releaseBinding(labelphase.New), rr)...).Build()

	require.NoError(t, testMigrator(c).Promote(ctx, PromoteOptions{Phase: labelphase.New, Force: true}))
	assert.Empty(t, heldBy(getRelease(t, c)))
}

func TestPromoteRefusesReleaseHeldByGateways(t *testing.T) {
	ctx := context.Background()
	rr := boundRelease("api-development", labelphase.Legacy, "")
	rr.Annotations = map[string]string{renderedrelease.HoldAnnotation: holderGateways}
	c := fake.NewClientBuilder().WithScheme(Scheme()).
		WithObjects(append(planesObjects(), releaseBinding(labelphase.Legacy), rr)...).Build()

	err := testMigrator(c).Promote(ctx, PromoteOptions{Phase: labelphase.Hybrid})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "held by "+holderGateways)
	assert.Equal(t, labelphase.Legacy, labelphase.Of(getRelease(t, c)), "nothing moves")
}

func TestPromoteBackToLegacyHandsBackAlertRules(t *testing.T) {
	ctx := context.Background()
	s := Scheme()
	legacyRule := openchoreov1alpha1.LegacyGroupVersion.WithKind("ObservabilityAlertRule")
	s.AddKnownTypeWithName(legacyRule, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(legacyRule.GroupVersion().WithKind("ObservabilityAlertRuleList"), &unstructured.UnstructuredList{})

	rr := boundRelease("api-development-obs", labelphase.Hybrid, targetPlaneObservability)
	ruleLabels := map[string]string{labels.Legacy(labels.LabelKeyRenderedReleaseUID): string(rr.UID)}
	current := &openchoreov1alpha1.ObservabilityAlertRule{ObjectMeta: metav1.ObjectMeta{
		Name: "high-latency", Namespace: routeNS, Labels: ruleLabels,
		Finalizers: []string{observabilityalertrule.AlertRuleCleanupFinalizer},
	}}
	now := metav1.Now()
	terminating := &unstructured.Unstructured{}
	terminating.SetGroupVersionKind(legacyRule)
	terminating.SetNamespace(routeNS)
	terminating.SetName("high-latency")
	terminating.SetLabels(ruleLabels)
	terminating.SetFinalizers([]string{"openchoreo.dev/alertrule-cleanup"})
	terminating.SetDeletionTimestamp(&now)
	other := current.DeepCopy()
	other.Name = "other-release-rule"
	other.Labels = map[string]string{labels.Legacy(labels.LabelKeyRenderedReleaseUID): "another-release"}

	c := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(renderOnLabel(t)).
		WithObjects(append(planesObjects(), releaseBinding(labelphase.Hybrid), rr, current, terminating, other)...).Build()

	require.NoError(t, testMigrator(c).Promote(ctx, PromoteOptions{Phase: labelphase.Legacy}))

	after := &openchoreov1alpha1.ObservabilityAlertRule{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(current), after))
	assert.Contains(t, after.Annotations, observabilityalertrule.AnnotationKeepBackendRule,
		"removing the openriti.dev rule leaves its backend rule to the openchoreo.dev one")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(other), after))
	assert.NotContains(t, after.Annotations, observabilityalertrule.AnnotationKeepBackendRule, "other releases' rules are left alone")

	gone := &unstructured.Unstructured{}
	gone.SetGroupVersionKind(legacyRule)
	err := c.Get(ctx, client.ObjectKeyFromObject(terminating), gone)
	assert.True(t, apierrors.IsNotFound(err), "the terminating openchoreo.dev rule is removed, so the release creates it again")

	rrAfter := &openchoreov1alpha1.RenderedRelease{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rr), rrAfter))
	assert.Equal(t, labelphase.Legacy, labelphase.Of(rrAfter))
	assert.Empty(t, heldBy(rrAfter))
}

func TestScopeMatches(t *testing.T) {
	b := releaseBinding(labelphase.Legacy)
	assert.True(t, Scope{}.matches("ReleaseBinding", b))
	assert.True(t, Scope{Namespace: "default", Project: "app", Environment: "development", Component: "api"}.matches("ReleaseBinding", b))
	assert.False(t, Scope{Environment: "production"}.matches("ReleaseBinding", b))
	assert.False(t, Scope{Component: "api"}.matches("ProjectReleaseBinding", b), "only ReleaseBindings have a component")
	assert.Equal(t, "project app, environment development", Scope{Project: "app", Environment: "development"}.String())
}

func TestDeletedReleaseNeedsNoHold(t *testing.T) {
	ctx := context.Background()
	gone := boundRelease("gone", labelphase.Hybrid, "")
	gone.Annotations = map[string]string{renderedrelease.HoldAnnotation: holderPromote}
	m := testMigrator(fake.NewClientBuilder().WithScheme(Scheme()).Build())

	assert.NoError(t, m.release(ctx, gone, holderPromote), "lifting the hold of a deleted release is done")
	assert.NoError(t, m.hold(ctx, boundRelease("gone-too", labelphase.Hybrid, ""), holderPromote))
	assert.NoError(t, m.moveRelease(ctx, gone, labelphase.New), "a release deleted while it moves needs nothing more")
}
