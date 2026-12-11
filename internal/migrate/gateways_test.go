// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

var testMoves = []gatewayMove{{name: "gateway-default", from: "openchoreo-data-plane", to: "openriti-data-plane"}}

func testMigrator(c client.Client) *Migrator {
	return &Migrator{opts: Options{Out: io.Discard, Timeout: 50 * time.Millisecond, Poll: 10 * time.Millisecond}, cp: c}
}

func manifest(t *testing.T, id string, obj map[string]any) openchoreov1alpha1.RenderedManifest {
	t.Helper()
	raw, err := json.Marshal(obj)
	require.NoError(t, err)
	return openchoreov1alpha1.RenderedManifest{ID: id, Object: &runtime.RawExtension{Raw: raw}}
}

func httpRoute(name, gatewayNamespace string) map[string]any {
	return map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "HTTPRoute",
		"metadata":   map[string]any{"name": name, "namespace": "dp-default-app-development"},
		"spec": map[string]any{"parentRefs": []any{
			map[string]any{"name": "gateway-default", "namespace": gatewayNamespace},
		}},
	}
}

func release(name string, resources ...openchoreov1alpha1.RenderedManifest) *openchoreov1alpha1.RenderedRelease {
	return &openchoreov1alpha1.RenderedRelease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       openchoreov1alpha1.RenderedReleaseSpec{EnvironmentName: "development", Resources: resources},
	}
}

func TestWithArg(t *testing.T) {
	args := []string{"--a", "--b"}

	got, changed := withArg(args, "--c", true)
	assert.True(t, changed)
	assert.Equal(t, []string{"--a", "--b", "--c"}, got)

	got, changed = withArg(args, "--a", true)
	assert.False(t, changed)
	assert.Equal(t, args, got)

	got, changed = withArg(args, "--a", false)
	assert.True(t, changed)
	assert.Equal(t, []string{"--b"}, got)

	_, changed = withArg(args, "--c", false)
	assert.False(t, changed)
	assert.Equal(t, []string{"--a", "--b"}, args, "the input is not modified")
}

func TestRenderedRoutes(t *testing.T) {
	rr := release("api",
		manifest(t, "old", httpRoute("api-old", "openchoreo-data-plane")),
		manifest(t, "new", httpRoute("api-new", "openriti-data-plane")),
		manifest(t, "service", map[string]any{
			"apiVersion": "v1", "kind": "Service",
			"metadata": map[string]any{"name": "api", "namespace": "dp-default-app-development"},
		}),
	)

	routes := renderedRoutes(rr)
	require.Len(t, routes, 2)
	assert.Equal(t, "HTTPRoute/dp-default-app-development/api-old", routeKey(routes[0]))
	assert.True(t, namesMove(routes[0], testMoves))
	assert.False(t, namesMove(routes[1], testMoves))
}

func TestWaitReleasesRendered(t *testing.T) {
	ctx := context.Background()

	t.Run("passes once no release routes to an old gateway", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(
			release("api", manifest(t, "route", httpRoute("api", "openriti-data-plane"))),
		).Build()
		require.NoError(t, testMigrator(c).waitReleasesRendered(ctx, testMoves))
	})

	t.Run("names the releases that still route to an old gateway", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(
			release("api", manifest(t, "route", httpRoute("api", "openriti-data-plane"))),
			release("web", manifest(t, "route", httpRoute("web", "openchoreo-data-plane"))),
		).Build()
		err := testMigrator(c).waitReleasesRendered(ctx, testMoves)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "default/web")
		assert.NotContains(t, err.Error(), "default/api")
		assert.Contains(t, err.Error(), "stays disabled")
	})
}

func TestReleaseRoutes(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(
		release("api", manifest(t, "route", httpRoute("api", "openchoreo-data-plane"))),
	).Build()
	released, err := testMigrator(c).releaseRoutes(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"HTTPRoute/dp-default-app-development/api": true}, released)
}

func TestSetManagerArg(t *testing.T) {
	ctx := context.Background()
	deployment := func(container string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "controller-manager", Namespace: "openriti-control-plane"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "sidecar", Args: []string{"--sidecar"}},
				{Name: container, Args: []string{"--leader-elect"}},
			}}}},
		}
	}
	args := func(t *testing.T, c client.Client) []string {
		t.Helper()
		d := &appsv1.Deployment{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "openriti-control-plane", Name: "controller-manager"}, d))
		assert.Equal(t, []string{"--sidecar"}, d.Spec.Template.Spec.Containers[0].Args, "other containers are left alone")
		return d.Spec.Template.Spec.Containers[1].Args
	}

	c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(deployment(managerContainer)).Build()
	m := testMigrator(c)
	d := deployment(managerContainer)

	require.NoError(t, m.setManagerArg(ctx, d, disableRenderedReleaseArg, true))
	assert.Equal(t, []string{"--leader-elect", "--disable-renderedrelease-controller"}, args(t, c))

	require.NoError(t, m.setManagerArg(ctx, d, disableRenderedReleaseArg, true))
	assert.Equal(t, []string{"--leader-elect", "--disable-renderedrelease-controller"}, args(t, c), "added once")

	require.NoError(t, m.setManagerArg(ctx, d, disableRenderedReleaseArg, false))
	assert.Equal(t, []string{"--leader-elect"}, args(t, c))

	other := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(deployment("controller")).Build()
	assert.ErrorContains(t, testMigrator(other).setManagerArg(ctx, deployment("controller"), disableRenderedReleaseArg, true),
		"has no manager container")
}
