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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

var testMoves = []gatewayMove{{name: "gateway-default", from: "openchoreo-data-plane", to: "openriti-data-plane"}}

func testMigrator(c client.Client) *Migrator {
	return &Migrator{opts: Options{Out: io.Discard, Timeout: 50 * time.Millisecond, Poll: 10 * time.Millisecond,
		ControlPlaneNamespace: "openchoreo-control-plane"}, cp: c, planes: map[string]client.Client{}}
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

	t.Run("passes once no held release routes to an old gateway", func(t *testing.T) {
		api := release("api", manifest(t, "route", httpRoute("api", "openriti-data-plane")))
		c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(api).Build()
		require.NoError(t, testMigrator(c).waitReleasesRendered(ctx, []*openchoreov1alpha1.RenderedRelease{api}, testMoves))
	})

	t.Run("names the held releases that still route to an old gateway", func(t *testing.T) {
		api := release("api", manifest(t, "route", httpRoute("api", "openriti-data-plane")))
		web := release("web", manifest(t, "route", httpRoute("web", "openchoreo-data-plane")))
		other := release("other", manifest(t, "route", httpRoute("other", "openchoreo-data-plane")))
		c := fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(api, web, other).Build()
		err := testMigrator(c).waitReleasesRendered(ctx, []*openchoreov1alpha1.RenderedRelease{api, web}, testMoves)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "default/web")
		assert.NotContains(t, err.Error(), "default/api")
		assert.NotContains(t, err.Error(), "default/other", "releases that are not held are not checked")
		assert.Contains(t, err.Error(), "stay held")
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
