// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// rollbackScheme is the migration's scheme with the openchoreo.dev kinds of copyTestKinds and
// the Gateway API kinds, which the tests handle as unstructured objects.
func rollbackScheme() *runtime.Scheme {
	s := Scheme()
	for _, k := range copyTestKinds {
		legacy := openchoreov1alpha1.LegacyGroupVersion.WithKind(k.kind)
		s.AddKnownTypeWithName(legacy, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(legacy.GroupVersion().WithKind(k.kind+"List"), &unstructured.UnstructuredList{})
	}
	gvks := append([]schema.GroupVersionKind{gatewayGVK}, routeGVKs...)
	for _, gvk := range gvks {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	return s
}

// copyStatusObjects are the openriti.dev kinds of copyTestKinds, whose status is a subresource.
func copyStatusObjects(t *testing.T, s *runtime.Scheme) []client.Object {
	t.Helper()
	var out []client.Object
	for _, k := range copyTestKinds {
		typed, err := s.New(openchoreov1alpha1.GroupVersion.WithKind(k.kind))
		require.NoError(t, err)
		out = append(out, typed.(client.Object))
	}
	return out
}

func copyCRDs() []client.Object {
	var out []client.Object
	for _, k := range copyTestKinds {
		out = append(out, crd("openchoreo.dev", k.kind, k.plural, k.namespaced), crd("openriti.dev", k.kind, k.plural, k.namespaced))
	}
	return out
}

func frozenControlPlane() []client.Object {
	policy, binding := freezePolicy()
	return []client.Object{
		policy, binding,
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "openchoreo-control-plane", Name: "controller-manager",
				Annotations: map[string]string{annotationReplicas: "2"},
			},
			Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](0)},
		},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", Labels: map[string]string{"openchoreo.dev/control-plane": "true"}}},
	}
}

func TestRollbackAfterCopy(t *testing.T) {
	ctx := context.Background()
	project := legacyObject("Project", "default", "shop", "project-uid")
	component := withOwner(legacyObject("Component", "default", "api", "component-uid"), project, false)
	rb := withOwner(legacyObject("ReleaseBinding", "default", "api-dev", "rb-uid"), component, true)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "api-git",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "openchoreo.dev/v1alpha1", Kind: "Component", Name: "api", UID: "component-uid"}},
	}}
	objs := append(append(frozenControlPlane(), copyCRDs()...), project, component, rb, secret)
	s := rollbackScheme()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(copyStatusObjects(t, s)...).
		WithInterceptorFuncs(interceptor.Funcs{
			// The API server gives every new object a UID of its own; the fake client does not.
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(types.UID("new-" + obj.GetObjectKind().GroupVersionKind().Kind + "-" + obj.GetName()))
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	m := NewWithClients(Options{ControlPlaneNamespace: "openchoreo-control-plane"}, c, nil)
	require.NoError(t, m.Copy(ctx, CopyOptions{}))

	require.NoError(t, m.Rollback(ctx, RollbackOptions{}))

	for _, kind := range []string{"Project", "Component", "ReleaseBinding"} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(kind + "List"))
		require.NoError(t, c.List(ctx, list))
		assert.Empty(t, list.Items, "the %s copies are removed", kind)
	}
	gotSecret := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(secret), gotSecret))
	require.Len(t, gotSecret.OwnerReferences, 1)
	assert.Equal(t, "openchoreo.dev/v1alpha1", gotSecret.OwnerReferences[0].APIVersion, "the secret is owned by the old object again")
	assert.Equal(t, types.UID("component-uid"), gotSecret.OwnerReferences[0].UID)

	frozen, err := m.frozen(ctx)
	require.NoError(t, err)
	assert.False(t, frozen, "the control plane is unfrozen")
	cm := &appsv1.Deployment{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "openchoreo-control-plane", Name: "controller-manager"}, cm))
	assert.Equal(t, int32(2), ptr.Deref(cm.Spec.Replicas, 0))
}

func TestRollbackRefuses(t *testing.T) {
	ctx := context.Background()
	copyOf := func(kind, ns, name, legacyUID string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(kind))
		obj.SetNamespace(ns)
		obj.SetName(name)
		if legacyUID != "" {
			obj.SetAnnotations(map[string]string{labels.AnnotationKeyLegacyUID: legacyUID})
		}
		return obj
	}
	hybrid := copyOf("ReleaseBinding", "default", "api-dev", "rb-uid")
	hybrid.SetLabels(map[string]string{labels.LabelKeyLabelMigrationPhase: string(labelphase.Hybrid)})
	created := copyOf("Project", "default", "new-project", "")
	bootstrapped := copyOf("ClusterComponentType", "", "worker", "")
	bootstrapped.SetLabels(map[string]string{labelBootstrap: "true"})
	env := &openchoreov1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "development", Namespace: "default"}}
	env.Spec.DataPlaneRef = &openchoreov1alpha1.DataPlaneRef{Kind: "ClusterDataPlane", Name: "default"}
	env.Spec.Gateway.Ingress = &openchoreov1alpha1.GatewayNetworkSpec{External: &openchoreov1alpha1.GatewayEndpointSpec{
		Name: gatewayNm, Namespace: newDP,
	}}
	relocatedDP := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: newDP, Annotations: map[string]string{annotationRelocatedFrom: oldDP}}}

	// A release its binding has not rendered in legacy yet, and one whose objects were never applied.
	stillHybrid := boundRelease("api-dev", labelphase.Hybrid, "")
	stillHybrid.Annotations = map[string]string{labels.AnnotationKeyLegacyUID: "rr-uid"}
	unapplied := boundRelease("web-dev", labelphase.Legacy, "", manifest(t, "config", map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "web-config", "namespace": routeNS},
	}))
	unapplied.Annotations = map[string]string{labels.AnnotationKeyLegacyUID: "web-rr-uid"}
	var planes []client.Object
	for _, obj := range planesObjects() {
		if _, isEnv := obj.(*openchoreov1alpha1.Environment); !isEnv {
			planes = append(planes, obj)
		}
	}
	objs := append(append(append(frozenControlPlane(), copyCRDs()...), planes...),
		hybrid, created, bootstrapped, env, relocatedDP, stillHybrid, unapplied)
	c := fake.NewClientBuilder().WithScheme(rollbackScheme()).WithObjects(objs...).Build()
	m := NewWithClients(Options{ControlPlaneNamespace: "openchoreo-control-plane"}, c, nil)

	err := m.Rollback(ctx, RollbackOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ReleaseBinding default/api-dev is in phase hybrid; move it back with promote --phase legacy")
	assert.Contains(t, err.Error(), "environment default/development routes through openriti-data-plane/gateway-default")
	assert.Contains(t, err.Error(), "Project default/new-project was created through OpenRiti")
	assert.NotContains(t, err.Error(), "worker", "objects the chart created are only a warning")
	assert.Contains(t, err.Error(), "RenderedRelease default/api-dev is rendered in phase hybrid, not legacy")
	assert.Contains(t, err.Error(), "RenderedRelease default/web-dev is not applied in the legacy phase: ConfigMap "+routeNS+"/web-config does not exist")

	frozen, err := m.frozen(ctx)
	require.NoError(t, err)
	assert.True(t, frozen, "nothing changes")
}

// fakeHelm writes a helm stand-in that keeps the releases of each namespace as files under
// dir, and returns its path.
func fakeHelm(t *testing.T, dir string) string {
	t.Helper()
	script := `#!/bin/sh
state="` + dir + `"
echo "$*" >> "$state/log"
cmd="$1"; shift
case "$cmd" in
list)
  ns="$2"; first=1; printf '['
  for f in "$state/releases/$ns"/*; do
    [ -e "$f" ] || continue
    [ $first -eq 1 ] || printf ','
    first=0; printf '{"name":"%s"}' "$(basename "$f")"
  done
  printf ']' ;;
get)
  name="$2"; ns="$4"
  case "$1" in
  metadata) read chart version < "$state/releases/$ns/$name"
    printf '{"chart":"%s","version":"%s","deployedAt":"2026-01-01T00:00:00Z"}' "$chart" "$version" ;;
  manifest) ;;
  values) echo '{}' ;;
  esac ;;
uninstall) rm -f "$state/releases/$3/$1" ;;
install) mkdir -p "$state/releases/$6"; echo "$(basename "$2") $4" > "$state/releases/$6/$1"; cp "$8" "$state/values-$6-$1" ;;
esac
`
	path := filepath.Join(dir, "helm")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700)) //nolint:gosec // the helm stand-in runs as a program
	return path
}

func addHelmRelease(t *testing.T, dir, ns, name, chart, version string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "releases", ns), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "releases", ns, name), []byte(chart+" "+version+"\n"), 0o600))
}

func TestMoveBack(t *testing.T) {
	ctx := context.Background()
	const from, to = "openchoreo-observability-plane", "openriti-observability-plane"
	dir := t.TempDir()
	addHelmRelease(t, dir, to, "openriti-observability-plane", "openriti-observability-plane", "1.4.0")
	addHelmRelease(t, dir, to, "observability-logs-opensearch", "observability-logs-opensearch", "0.3.0")

	moves, err := json.Marshal([]moduleMove{{
		Release:  helmRelease{Name: "observability-logs-opensearch", Namespace: from, Chart: "observability-logs-opensearch", Version: "0.3.0"},
		Ref:      "oci://example.com/charts/observability-logs-opensearch",
		Original: map[string]any{"openSearch": map[string]any{"replicas": float64(1)}},
	}})
	require.NoError(t, err)
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	gw.SetNamespace(from)
	gw.SetName(gatewayNm)
	gwJSON, err := json.Marshal(gw.Object)
	require.NoError(t, err)

	original := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: from, Name: "data-opensearch-0", Labels: map[string]string{"app": "opensearch"}},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	originalJSON, err := json.Marshal(original)
	require.NoError(t, err)
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-data", Annotations: map[string]string{annotationOriginalClaim: string(originalJSON)}},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			ClaimRef:                      &corev1.ObjectReference{Namespace: to, Name: "data-opensearch-0"},
		},
	}
	carried := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: to, Name: "data-opensearch-0"}}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: from, Name: "observer", Annotations: map[string]string{
			annotationService: `{"type":"NodePort","externalTrafficPolicy":"Local","ports":[{"port":8080,"protocol":"TCP","nodePort":30080}]}`,
		}},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Ports: []corev1.ServicePort{{Port: 8080, Protocol: corev1.ProtocolTCP}}},
	}
	observer := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: from, Name: "observer", Annotations: map[string]string{annotationReplicas: "2"}},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](0)},
	}

	c := fake.NewClientBuilder().WithScheme(rollbackScheme()).
		WithObjects(
			pv, carried, service, observer,
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: from, Name: rollbackConfigMap}, Data: map[string]string{"releases": string(moves)}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: from, Name: gatewaysConfigMap}, Data: map[string]string{gatewayNm: string(gwJSON)}},
		).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				// The volume binds to the claim it names, as the PV controller would bind it.
				if v, ok := obj.(*corev1.PersistentVolume); ok && v.Spec.ClaimRef != nil && v.Spec.ClaimRef.Namespace == from {
					claim := &corev1.PersistentVolumeClaim{}
					if err := c.Get(ctx, client.ObjectKey{Namespace: from, Name: v.Spec.ClaimRef.Name}, claim); err != nil {
						return err
					}
					claim.Status.Phase = corev1.ClaimBound
					return c.Status().Update(ctx, claim)
				}
				return nil
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				// kgateway programs the gateway.
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == gatewayKind {
					_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Programmed", "status": "True"}}, "status", "conditions")
					_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"value": "10.0.0.1"}}, "status", "addresses")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	m := testMigrator(c)
	m.opts.Helm = fakeHelm(t, dir)

	require.NoError(t, m.moveBack(ctx, from, to, map[string]bool{to: true}))

	entries, err := os.ReadDir(filepath.Join(dir, "releases", to))
	require.NoError(t, err)
	assert.Empty(t, entries, "the releases of the new namespace are uninstalled")
	data, err := os.ReadFile(filepath.Join(dir, "values-"+from+"-observability-logs-opensearch"))
	require.NoError(t, err, "the module is installed again in the old namespace")
	values := map[string]any{}
	require.NoError(t, yaml.Unmarshal(data, &values))
	assert.Equal(t, map[string]any{"openSearch": map[string]any{"replicas": float64(1)}}, values, "with its original values")
	log, err := os.ReadFile(filepath.Join(dir, "log"))
	require.NoError(t, err)
	assert.Contains(t, string(log), "install observability-logs-opensearch oci://example.com/charts/observability-logs-opensearch --version 0.3.0 --namespace "+from)

	gotPV := &corev1.PersistentVolume{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pv), gotPV))
	assert.Equal(t, from, gotPV.Spec.ClaimRef.Namespace, "the volume is bound to its claim in the old namespace")
	assert.Equal(t, corev1.PersistentVolumeReclaimDelete, gotPV.Spec.PersistentVolumeReclaimPolicy, "its reclaim policy is restored")
	assert.NotContains(t, gotPV.Annotations, annotationOriginalClaim)
	claim := &corev1.PersistentVolumeClaim{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: from, Name: "data-opensearch-0"}, claim))
	assert.Equal(t, "opensearch", claim.Labels["app"])
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(carried), &corev1.PersistentVolumeClaim{})))

	gotService := &corev1.Service{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(service), gotService))
	assert.Equal(t, corev1.ServiceTypeNodePort, gotService.Spec.Type)
	assert.Equal(t, int32(30080), gotService.Spec.Ports[0].NodePort)
	assert.Equal(t, corev1.ServiceExternalTrafficPolicyLocal, gotService.Spec.ExternalTrafficPolicy)

	gotObserver := &appsv1.Deployment{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(observer), gotObserver))
	assert.Equal(t, int32(2), ptr.Deref(gotObserver.Spec.Replicas, 0))

	restored := &unstructured.Unstructured{}
	restored.SetGroupVersionKind(gatewayGVK)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: from, Name: gatewayNm}, restored), "the deleted gateway is created again")
	for _, name := range []string{rollbackConfigMap, gatewaysConfigMap} {
		err := c.Get(ctx, client.ObjectKey{Namespace: from, Name: name}, &corev1.ConfigMap{})
		assert.True(t, apierrors.IsNotFound(err), "the %s record is removed", name)
	}
}

func TestRestoredOwnerRefs(t *testing.T) {
	refs := []metav1.OwnerReference{
		{APIVersion: "openriti.dev/v1alpha1", Kind: "Component", Name: "api", UID: "new-uid"},
		{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "cm-uid"},
		{APIVersion: "openriti.dev/v1alpha1", Kind: "Project", Name: "created", UID: "no-copy"},
	}
	out, changed := restoredOwnerRefs(refs, map[types.UID]types.UID{"new-uid": "old-uid"})
	assert.True(t, changed)
	assert.Equal(t, metav1.OwnerReference{APIVersion: "openchoreo.dev/v1alpha1", Kind: "Component", Name: "api", UID: "old-uid"}, out[0])
	assert.Equal(t, refs[1], out[1])
	assert.Equal(t, refs[2], out[2], "an owner that copies nothing is left as it is")
	assert.True(t, strings.HasPrefix(refs[0].APIVersion, "openriti.dev"), "the input is not modified")
}
