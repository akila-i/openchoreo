// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller/renderedrelease"
)

const (
	oldCPNamespace = "openchoreo-control-plane"
	newCPNamespace = "openriti-control-plane"
	oldDP          = "openchoreo-data-plane"
	newDP          = "openriti-data-plane"
	routeNS        = "dp-default-app-development"
	gatewayNm      = "gateway-default"
)

// gatewayCluster is a control plane cluster with a relocated data plane: the old and the new
// gateway, an environment that falls back on its data plane's gateway, and a release whose
// route is attached to the old gateway. Its interceptors stand in for the binding controller,
// which renders the release for the environment's gateway when the environment changes, and
// for the RenderedRelease controller, which applies the release when its hold is lifted.
func gatewayCluster(t *testing.T, newGatewayAddress bool) client.Client {
	t.Helper()
	s := Scheme()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Namespace"), meta.RESTScopeRoot)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
	mapper.Add(openchoreov1alpha1.GroupVersion.WithKind("ClusterDataPlane"), meta.RESTScopeRoot)
	for _, kind := range []string{"DataPlane", "Environment", "RenderedRelease"} {
		mapper.Add(openchoreov1alpha1.GroupVersion.WithKind(kind), meta.RESTScopeNamespace)
	}
	for _, gvk := range append([]schema.GroupVersionKind{gatewayGVK}, routeGVKs...) {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}

	relocated := func(name, from, plane string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			annotationRelocatedFrom: from, annotationRelocatedPlane: plane,
		}}}
	}
	gateway := func(ns string, address bool) *unstructured.Unstructured {
		gw := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Programmed", "status": "True"}},
		}}}
		if address {
			_ = unstructured.SetNestedSlice(gw.Object, []any{map[string]any{"value": ns + ".example.com"}}, "status", "addresses")
		}
		gw.SetGroupVersionKind(gatewayGVK)
		gw.SetNamespace(ns)
		gw.SetName(gatewayNm)
		return gw
	}
	// unnamed is a data-plane gateway that no data plane or environment names.
	unnamed := func(ns string) *unstructured.Unstructured {
		gw := gateway(ns, true)
		gw.SetName("gateway-internal")
		return gw
	}
	accepted := func(ns string) map[string]any {
		return map[string]any{
			"parentRef":  map[string]any{"name": gatewayNm, "namespace": ns},
			"conditions": []any{map[string]any{"type": "Accepted", "status": "True"}},
		}
	}
	route := &unstructured.Unstructured{Object: httpRoute("api", oldDP)}
	_ = unstructured.SetNestedSlice(route.Object, []any{accepted(oldDP), accepted(newDP)}, "status", "parents")
	route.SetGroupVersionKind(routeGVKs[0])

	cdp := &openchoreov1alpha1.ClusterDataPlane{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	cdp.Spec.Gateway.Ingress = &openchoreov1alpha1.GatewayNetworkSpec{External: &openchoreov1alpha1.GatewayEndpointSpec{
		Name: gatewayNm, Namespace: oldDP, HTTP: &openchoreov1alpha1.GatewayListenerSpec{Port: 19080, Host: "apps.example.com"},
	}}
	env := &openchoreov1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "development", Namespace: "default"}}
	env.Spec.DataPlaneRef = &openchoreov1alpha1.DataPlaneRef{Kind: "ClusterDataPlane", Name: "default"}
	rr := release("api-development", manifest(t, "route", httpRoute("api", oldDP)))

	return fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).
		WithObjects(
			relocated(newCPNamespace, oldCPNamespace, planeControl), relocated(newDP, oldDP, "data-plane"),
			gateway(oldDP, true), gateway(newDP, newGatewayAddress), gateway(oldCPNamespace, true), gateway(newCPNamespace, true),
			unnamed(oldDP), unnamed(newDP), route, cdp, env, rr,
		).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
			patch client.Patch, opts ...client.PatchOption) error {
			if err := c.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			switch o := obj.(type) {
			case *openchoreov1alpha1.Environment:
				// The binding renders the release for the environment's gateway.
				ns := oldDP
				if o.Spec.Gateway.Ingress != nil && o.Spec.Gateway.Ingress.External != nil {
					ns = o.Spec.Gateway.Ingress.External.Namespace
				}
				current := &openchoreov1alpha1.RenderedRelease{}
				if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "api-development"}, current); err != nil {
					return err
				}
				current.Spec.Resources = []openchoreov1alpha1.RenderedManifest{manifest(t, "route", httpRoute("api", ns))}
				return c.Update(ctx, current)
			case *openchoreov1alpha1.RenderedRelease:
				if heldBy(o) != "" {
					return nil
				}
				// The hold is lifted: the controller applies the release's route.
				rendered := renderedRoutes(o)[0]
				live := &unstructured.Unstructured{}
				live.SetGroupVersionKind(routeGVKs[0])
				if err := c.Get(ctx, client.ObjectKeyFromObject(rendered), live); err != nil {
					return err
				}
				refs, _, _ := unstructured.NestedSlice(rendered.Object, "spec", "parentRefs")
				_ = unstructured.SetNestedSlice(live.Object, refs, "spec", "parentRefs")
				return c.Update(ctx, live)
			}
			return nil
		}}).
		Build()
}

func liveParents(t *testing.T, c client.Client) []string {
	t.Helper()
	r := &unstructured.Unstructured{}
	r.SetGroupVersionKind(routeGVKs[0])
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: routeNS, Name: "api"}, r))
	refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
	var out []string
	for _, ref := range refs {
		rm := ref.(map[string]any)
		out = append(out, rm["namespace"].(string))
	}
	return out
}

func getEnvironment(t *testing.T, c client.Client) *openchoreov1alpha1.Environment {
	t.Helper()
	env := &openchoreov1alpha1.Environment{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "development"}, env))
	return env
}

func getRelease(t *testing.T, c client.Client) *openchoreov1alpha1.RenderedRelease {
	t.Helper()
	rr := &openchoreov1alpha1.RenderedRelease{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api-development"}, rr))
	return rr
}

func TestEnvironmentCutover(t *testing.T) {
	ctx := context.Background()
	c := gatewayCluster(t, true)
	m := testMigrator(c)
	opts := GatewaysOptions{Namespace: "default", Environment: "development"}

	t.Run("prepare attaches the route to both gateways and holds the release", func(t *testing.T) {
		prepare := opts
		prepare.Prepare = true
		require.NoError(t, m.Gateways(ctx, prepare))
		assert.Equal(t, []string{oldDP, newDP}, liveParents(t, c))
		assert.Equal(t, holderGateways, getRelease(t, c).Annotations[renderedrelease.HoldAnnotation])
		assert.Nil(t, getEnvironment(t, c).Spec.Gateway.Ingress, "the environment is not moved yet")
	})

	t.Run("the cutover moves the environment and its route to the new gateway", func(t *testing.T) {
		require.NoError(t, m.Gateways(ctx, opts))
		env := getEnvironment(t, c)
		require.NotNil(t, env.Spec.Gateway.Ingress)
		assert.Equal(t, newDP, env.Spec.Gateway.Ingress.External.Namespace)
		assert.Equal(t, 19080, int(env.Spec.Gateway.Ingress.External.HTTP.Port), "the data plane's setting is copied")
		assert.Equal(t, "ingress.external", env.Annotations[annotationGatewayOverrides])
		assert.Equal(t, []string{newDP}, liveParents(t, c))
		assert.Empty(t, heldBy(getRelease(t, c)), "the hold is lifted")

		old := &unstructured.Unstructured{}
		old.SetGroupVersionKind(gatewayGVK)
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: oldDP, Name: gatewayNm}, old),
			"the old gateway stays for the other environments")
	})

	t.Run("running it again changes nothing", func(t *testing.T) {
		require.NoError(t, m.Gateways(ctx, opts))
		assert.Equal(t, []string{newDP}, liveParents(t, c))
	})

	t.Run("revert moves the environment back and drops the setting it was given", func(t *testing.T) {
		revert := opts
		revert.Revert = true
		require.NoError(t, m.Gateways(ctx, revert))
		env := getEnvironment(t, c)
		assert.Nil(t, env.Spec.Gateway.Ingress, "the environment falls back on its data plane again")
		assert.NotContains(t, env.Annotations, annotationGatewayOverrides)
		assert.Equal(t, []string{oldDP}, liveParents(t, c))
		assert.Empty(t, heldBy(getRelease(t, c)))
	})
}

func TestEnvironmentCutoverNeedsAnAddress(t *testing.T) {
	c := gatewayCluster(t, false)
	err := testMigrator(c).Gateways(context.Background(), GatewaysOptions{Namespace: "default", Environment: "development"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "single node")
	assert.Empty(t, heldBy(getRelease(t, c)), "nothing is held when the cutover cannot start")
	assert.Equal(t, []string{oldDP}, liveParents(t, c))
}

func gatewayExists(t *testing.T, c client.Client, ns, name string) bool {
	t.Helper()
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, gw)
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func TestPlatformCutoverLeavesDataPlaneGateways(t *testing.T) {
	c := gatewayCluster(t, true)
	require.NoError(t, testMigrator(c).Gateways(context.Background(), GatewaysOptions{Platform: true}))
	assert.False(t, gatewayExists(t, c, oldCPNamespace, gatewayNm), "the old control plane gateway is retired")
	assert.Equal(t, []string{oldDP}, liveParents(t, c), "the data plane's gateway is not a platform gateway")
	assert.True(t, gatewayExists(t, c, oldDP, "gateway-internal"),
		"a data-plane gateway that no plane resource names is not a platform gateway either")
	assert.Empty(t, heldBy(getRelease(t, c)))
}

func TestPlatformCutoverLeavesPreparedEnvironment(t *testing.T) {
	ctx := context.Background()
	c := gatewayCluster(t, true)
	m := testMigrator(c)
	require.NoError(t, m.Gateways(ctx, GatewaysOptions{Namespace: "default", Environment: "development", Prepare: true}))

	require.NoError(t, m.Gateways(ctx, GatewaysOptions{Platform: true}))
	assert.Equal(t, holderGateways, heldBy(getRelease(t, c)), "the environment's prepared cutover keeps its hold")
	assert.Equal(t, []string{oldDP, newDP}, liveParents(t, c), "and its route stays on both gateways")
}

func TestGatewaysOptionsValidate(t *testing.T) {
	assert.ErrorContains(t, GatewaysOptions{Platform: true, Environment: "dev", Namespace: "default"}.validate(), "pass one")
	assert.ErrorContains(t, GatewaysOptions{Revert: true}.validate(), "--environment")
	assert.ErrorContains(t, GatewaysOptions{Environment: "dev"}.validate(), "--namespace")
	assert.NoError(t, GatewaysOptions{Environment: "dev", Namespace: "default", Revert: true}.validate())
}
