// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

var copyTestKinds = []struct {
	kind, plural string
	namespaced   bool
}{
	{"Project", "projects", true},
	{"Component", "components", true},
	{"ReleaseBinding", "releasebindings", true},
	{"RenderedRelease", "renderedreleases", true},
	{"ClusterComponentType", "clustercomponenttypes", false},
}

func crd(group, kind, plural string, namespaced bool) *apiextensionsv1.CustomResourceDefinition {
	scope := apiextensionsv1.ClusterScoped
	if namespaced {
		scope = apiextensionsv1.NamespaceScoped
	}
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, Plural: plural},
			Scope: scope,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1alpha1", Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
			}},
		},
	}
}

func newCopyTestClient(t *testing.T, withNewCRDs bool, objs ...client.Object) client.Client {
	t.Helper()
	s := Scheme()
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, gvk := range []schema.GroupVersionKind{
		corev1.SchemeGroupVersion.WithKind("Namespace"),
		apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition"),
		admissionregistrationv1.SchemeGroupVersion.WithKind("ValidatingAdmissionPolicy"),
		admissionregistrationv1.SchemeGroupVersion.WithKind("ValidatingAdmissionPolicyBinding"),
	} {
		mapper.Add(gvk, meta.RESTScopeRoot)
	}
	for _, gvk := range append(coreOwnedKinds, appsv1.SchemeGroupVersion.WithKind("Deployment")) {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	var statusObjs []client.Object
	for _, k := range copyTestKinds {
		scope := meta.RESTScopeRoot
		if k.namespaced {
			scope = meta.RESTScopeNamespace
		}
		legacy := openchoreov1alpha1.LegacyGroupVersion.WithKind(k.kind)
		s.AddKnownTypeWithName(legacy, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(legacy.GroupVersion().WithKind(k.kind+"List"), &unstructured.UnstructuredList{})
		mapper.Add(legacy, scope)
		mapper.Add(openchoreov1alpha1.GroupVersion.WithKind(k.kind), scope)
		objs = append(objs, crd("openchoreo.dev", k.kind, k.plural, k.namespaced))
		if withNewCRDs {
			objs = append(objs, crd("openriti.dev", k.kind, k.plural, k.namespaced))
		}
		typed, err := s.New(openchoreov1alpha1.GroupVersion.WithKind(k.kind))
		require.NoError(t, err)
		statusObjs = append(statusObjs, typed.(client.Object))
	}
	return fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).
		WithObjects(objs...).WithStatusSubresource(statusObjs...).Build()
}

func frozenObjects() []client.Object {
	policy, binding := freezePolicy()
	return []client.Object{
		policy, binding,
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "openchoreo-control-plane", Name: "controller-manager"},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](0)},
		},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", Labels: map[string]string{"openchoreo.dev/control-plane": "true"}}},
	}
}

func withOwner(obj *unstructured.Unstructured, owner *unstructured.Unstructured, controller bool) *unstructured.Unstructured {
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: owner.GetAPIVersion(), Kind: owner.GetKind(), Name: owner.GetName(), UID: owner.GetUID(), Controller: ptr.To(controller),
	}})
	return obj
}

func TestCopy(t *testing.T) {
	ctx := context.Background()
	project := legacyObject("Project", "default", "shop", "project-uid")
	component := withOwner(legacyObject("Component", "default", "api", "component-uid"), project, false)
	component.SetFinalizers([]string{"openchoreo.dev/component-cleanup"})
	rb := withOwner(legacyObject("ReleaseBinding", "default", "api-dev", "rb-uid"), component, true)
	rb.Object["status"] = map[string]any{"conditions": []any{map[string]any{
		"type": "Ready", "status": "True", "reason": "Ready", "message": "", "lastTransitionTime": "2026-01-01T00:00:00Z",
	}}}
	rr := withOwner(legacyObject("RenderedRelease", "default", "api-dev", "rr-uid"), rb, true)
	cct := legacyObject("ClusterComponentType", "", "service", "cct-uid")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "api-git",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "openchoreo.dev/v1alpha1", Kind: "Component", Name: "api", UID: "component-uid"}},
	}}
	objs := append(frozenObjects(), project, component, rb, rr, cct, secret)
	c := newCopyTestClient(t, true, objs...)
	var out bytes.Buffer
	m := NewWithClients(Options{ControlPlaneNamespace: "openchoreo-control-plane", Out: &out}, c, nil)

	require.NoError(t, m.Copy(ctx, CopyOptions{}))

	get := func(kind, namespace, name string) *unstructured.Unstructured {
		t.Helper()
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(kind))
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj))
		return obj
	}
	newProject := get("Project", "default", "shop")
	newComponent := get("Component", "default", "api")
	newRB := get("ReleaseBinding", "default", "api-dev")
	newRR := get("RenderedRelease", "default", "api-dev")
	get("ClusterComponentType", "", "service")

	assert.Equal(t, "component-uid", newComponent.GetAnnotations()["openriti.dev/legacy-uid"])
	assert.Equal(t, []string{"openriti.dev/component-cleanup"}, newComponent.GetFinalizers())
	assert.Equal(t, "legacy", newRB.GetLabels()["openriti.dev/label-migration-phase"])
	assert.Equal(t, "legacy", newRR.GetLabels()["openriti.dev/label-migration-phase"])

	require.Len(t, newComponent.GetOwnerReferences(), 1)
	assert.Equal(t, newProject.GetUID(), newComponent.GetOwnerReferences()[0].UID)
	assert.Equal(t, "openriti.dev/v1alpha1", newComponent.GetOwnerReferences()[0].APIVersion)
	require.Len(t, newRR.GetOwnerReferences(), 1)
	assert.Equal(t, newRB.GetUID(), newRR.GetOwnerReferences()[0].UID)
	assert.True(t, *newRR.GetOwnerReferences()[0].Controller)

	conditions, _, _ := unstructured.NestedSlice(newRB.Object, "status", "conditions")
	require.Len(t, conditions, 1, "the status is copied")
	assert.Equal(t, "Ready", conditions[0].(map[string]any)["type"])

	gotSecret := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "api-git"}, gotSecret))
	require.Len(t, gotSecret.OwnerReferences, 1)
	assert.Equal(t, newComponent.GetUID(), gotSecret.OwnerReferences[0].UID)
	assert.Equal(t, "openriti.dev/v1alpha1", gotSecret.OwnerReferences[0].APIVersion)

	ns := &corev1.Namespace{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "default"}, ns))
	assert.Equal(t, "true", ns.Labels["openriti.dev/control-plane"])
	assert.Equal(t, "true", ns.Labels["openchoreo.dev/control-plane"])

	out.Reset()
	require.NoError(t, m.Copy(ctx, CopyOptions{}), "copy can run again")
	assert.Contains(t, out.String(), "copied 0 objects, 5 were copied before")
}

func TestCopyRefuses(t *testing.T) {
	ctx := context.Background()

	t.Run("without the openriti.dev CRDs", func(t *testing.T) {
		c := newCopyTestClient(t, false, frozenObjects()...)
		err := NewWithClients(Options{ControlPlaneNamespace: "openchoreo-control-plane"}, c, nil).Copy(ctx, CopyOptions{})
		require.ErrorContains(t, err, "openriti.dev CRDs are not installed")
	})

	t.Run("while not frozen", func(t *testing.T) {
		c := newCopyTestClient(t, true)
		err := NewWithClients(Options{ControlPlaneNamespace: "openchoreo-control-plane"}, c, nil).Copy(ctx, CopyOptions{})
		require.ErrorContains(t, err, "not frozen")
	})

	t.Run("while an object is deleted", func(t *testing.T) {
		deleted := legacyObject("Component", "default", "api", "u")
		deleted.SetFinalizers([]string{"openchoreo.dev/component-cleanup"})
		deleted.SetDeletionTimestamp(ptr.To(metav1.Now()))
		c := newCopyTestClient(t, true, append(frozenObjects(), deleted)...)
		err := NewWithClients(Options{ControlPlaneNamespace: "openchoreo-control-plane"}, c, nil).Copy(ctx, CopyOptions{})
		require.ErrorContains(t, err, "Component default/api")
	})

	t.Run("over an object that is no copy", func(t *testing.T) {
		other := &unstructured.Unstructured{}
		other.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind("Project"))
		other.SetNamespace("default")
		other.SetName("shop")
		c := newCopyTestClient(t, true, append(frozenObjects(), legacyObject("Project", "default", "shop", "u"), other)...)
		err := NewWithClients(Options{ControlPlaneNamespace: "openchoreo-control-plane"}, c, nil).Copy(ctx, CopyOptions{})
		require.ErrorContains(t, err, "not a copy")
	})
}
