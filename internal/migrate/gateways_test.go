// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labelphase"
)

const (
	oldCPNamespace = "openchoreo-control-plane"
	newCPNamespace = "openriti-control-plane"
	oldDP          = "openchoreo-data-plane"
	newDP          = "openriti-data-plane"
	routeNS        = "dp-default-app-development"
	gatewayNm      = "gateway-default"
)

func testMigrator(c client.Client) *Migrator {
	return &Migrator{opts: Options{Out: io.Discard, Timeout: 50 * time.Millisecond, Poll: 10 * time.Millisecond,
		ControlPlaneNamespace: oldCPNamespace}, cp: c, planes: map[string]client.Client{}}
}

func manifest(t *testing.T, id string, obj map[string]any) openchoreov1alpha1.RenderedManifest {
	t.Helper()
	raw, err := json.Marshal(obj)
	require.NoError(t, err)
	return openchoreov1alpha1.RenderedManifest{ID: id, Object: &runtime.RawExtension{Raw: raw}}
}

func release(name string, resources ...openchoreov1alpha1.RenderedManifest) *openchoreov1alpha1.RenderedRelease {
	return &openchoreov1alpha1.RenderedRelease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       openchoreov1alpha1.RenderedReleaseSpec{EnvironmentName: "development", Resources: resources},
	}
}

func getRelease(t *testing.T, c client.Client) *openchoreov1alpha1.RenderedRelease {
	t.Helper()
	rr := &openchoreov1alpha1.RenderedRelease{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api-development"}, rr))
	return rr
}

// gatewayScheme is the migration's scheme with the Gateway API kinds, which the tests handle
// as unstructured objects.
func gatewayScheme() *runtime.Scheme {
	s := Scheme()
	for _, gvk := range append([]schema.GroupVersionKind{gatewayGVK}, routeGVKs...) {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	return s
}

func testGateway(ns string, infraLabels map[string]any) *unstructured.Unstructured {
	gw := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"gatewayClassName": "kgateway",
		"infrastructure":   map[string]any{"labels": infraLabels},
	}}}
	gw.SetGroupVersionKind(gatewayGVK)
	gw.SetNamespace(ns)
	gw.SetName(gatewayNm)
	return gw
}

func infraLabels(t *testing.T, c client.Client, ns, name string) map[string]string {
	t.Helper()
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, gw))
	l, _, _ := unstructured.NestedStringMap(gw.Object, "spec", "infrastructure", "labels")
	return l
}

func TestLabelGateways(t *testing.T) {
	ctx := context.Background()
	full := map[string]any{"openchoreo.dev/system-component": "gateway"}
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		full[k] = "x"
	}
	c := fake.NewClientBuilder().WithScheme(gatewayScheme()).WithObjects(
		testGateway(oldDP, map[string]any{"openchoreo.dev/system-component": "gateway", "team": "platform"}),
	).Build()
	m := testMigrator(c)

	require.NoError(t, m.labelGateways(ctx, oldDP))
	assert.Equal(t, map[string]string{
		"openchoreo.dev/system-component": "gateway",
		"openriti.dev/system-component":   "gateway",
		"team":                            "platform",
	}, infraLabels(t, c, oldDP, gatewayNm))
	require.NoError(t, m.labelGateways(ctx, oldDP), "labeling again changes nothing")

	crowded := fake.NewClientBuilder().WithScheme(gatewayScheme()).WithObjects(testGateway(oldDP, full)).Build()
	err := testMigrator(crowded).labelGateways(ctx, oldDP)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Gateway API allows 8")
}

func TestDetachReleaseRoutesAndRestore(t *testing.T) {
	ctx := context.Background()
	route := func(name, release string, refs ...any) *unstructured.Unstructured {
		r := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"parentRefs": refs}}}
		r.SetGroupVersionKind(routeGVKs[0])
		r.SetNamespace(oldCPNamespace)
		r.SetName(name)
		r.SetAnnotations(map[string]string{helmReleaseName: release})
		return r
	}
	ownGateway := map[string]any{"name": gatewayNm}
	elsewhere := map[string]any{"name": "edge", "namespace": "edge-system"}
	api := route("openchoreo-api", "openchoreo-control-plane", ownGateway, elsewhere)
	other := route("identity", "thunder", ownGateway)
	c := fake.NewClientBuilder().WithScheme(gatewayScheme()).WithObjects(api, other).Build()
	m := testMigrator(c)
	parents := func(name string) []any {
		r := &unstructured.Unstructured{}
		r.SetGroupVersionKind(routeGVKs[0])
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: oldCPNamespace, Name: name}, r))
		refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
		return refs
	}

	require.NoError(t, m.detachReleaseRoutes(ctx, oldCPNamespace, "openchoreo-control-plane"))
	assert.Equal(t, []any{elsewhere}, parents("openchoreo-api"), "only the gateways of the namespace are detached")
	assert.Equal(t, []any{ownGateway}, parents("identity"), "routes of other releases are left alone")
	require.NoError(t, m.detachReleaseRoutes(ctx, oldCPNamespace, "openchoreo-control-plane"), "detaching again changes nothing")

	require.NoError(t, m.restoreParentRefs(ctx))
	assert.Equal(t, []any{ownGateway, elsewhere}, parents("openchoreo-api"), "rollback attaches the route again")
}

func TestGatewayValues(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(gatewayScheme()).WithObjects(
		testGateway(oldCPNamespace, nil), testGateway(oldDP, nil),
	).Build()
	m := testMigrator(c)

	values := map[string]any{"gateway": map[string]any{"tls": map[string]any{"enabled": true}}}
	require.NoError(t, m.gatewayValues(ctx, values, planeControl, oldCPNamespace))
	assert.Equal(t, map[string]any{
		"enabled":   false,
		"tls":       map[string]any{"enabled": true},
		"parentRef": map[string]any{"name": gatewayNm, "namespace": oldCPNamespace},
	}, values["gateway"])

	values = map[string]any{}
	require.NoError(t, m.gatewayValues(ctx, values, planeData, oldDP))
	assert.Equal(t, map[string]any{"enabled": false}, values["gateway"], "the data plane chart has no routes of its own")

	values = map[string]any{}
	require.NoError(t, m.gatewayValues(ctx, values, planeObservability, "openchoreo-observability-plane"))
	assert.Empty(t, values, "without an old gateway the chart creates its own")
}

func TestGatewayLabelProblems(t *testing.T) {
	ctx := context.Background()
	cdp := &openchoreov1alpha1.ClusterDataPlane{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	cdp.Spec.Gateway.Ingress = &openchoreov1alpha1.GatewayNetworkSpec{External: &openchoreov1alpha1.GatewayEndpointSpec{
		Name: gatewayNm, Namespace: oldDP,
	}}
	manager := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: newCPNamespace, Name: DefaultFreezeDeployments[0]},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: managerContainer},
		}}}},
	}
	newCP := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: newCPNamespace, Annotations: map[string]string{annotationRelocatedFrom: oldCPNamespace},
	}}
	c := fake.NewClientBuilder().WithScheme(gatewayScheme()).WithObjects(
		cdp, manager, newCP, testGateway(oldDP, map[string]any{"openchoreo.dev/system-component": "gateway"}),
	).Build()
	m := testMigrator(c)

	problems, err := m.gatewayLabelProblems(ctx)
	require.NoError(t, err)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "gateway openchoreo-data-plane/gateway-default labels its pods with openchoreo.dev/system-component only")

	err = m.Promote(ctx, PromoteOptions{Phase: labelphase.Native})
	require.Error(t, err, "promote refuses the native phase while a gateway would be shut out")
	assert.Contains(t, err.Error(), "network policies of the native phase")

	require.NoError(t, m.labelGateways(ctx, oldDP))
	problems, err = m.gatewayLabelProblems(ctx)
	require.NoError(t, err)
	assert.Empty(t, problems)
}

func TestCleanupKeepsNamespacesWithGateways(t *testing.T) {
	ctx := context.Background()
	const oldOP, newOP = "openchoreo-observability-plane", "openriti-observability-plane"
	dir := t.TempDir()
	addHelmRelease(t, dir, oldDP, "openchoreo-data-plane", "openchoreo-data-plane", "1.3.0")
	addHelmRelease(t, dir, oldOP, "openchoreo-observability-plane", "openchoreo-observability-plane", "1.3.0")
	relocated := func(name, from string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{annotationRelocatedFrom: from}}}
	}
	c := fake.NewClientBuilder().WithScheme(gatewayScheme()).WithObjects(
		relocated(newDP, oldDP), relocated(newOP, oldOP),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: oldDP}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: oldOP}},
		testGateway(oldDP, nil),
	).Build()
	m := testMigrator(c)
	m.opts.Helm = fakeHelm(t, dir)

	require.NoError(t, m.cleanupRelocated(ctx))

	_, err := os.Stat(filepath.Join(dir, "releases", oldDP, "openchoreo-data-plane"))
	require.NoError(t, err, "the release that manages the gateway stays")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: oldDP}, &corev1.Namespace{}), "and so does its namespace")
	_, err = os.Stat(filepath.Join(dir, "releases", oldOP, "openchoreo-observability-plane"))
	assert.True(t, os.IsNotExist(err), "a namespace without gateways loses its releases")
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: oldOP}, &corev1.Namespace{})))
}
