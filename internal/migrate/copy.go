// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// planeKinds are openchoreo.dev kinds whose objects live on a plane and are applied by
// RenderedReleases, not written to the control plane. They are not copied.
var planeKinds = map[string]bool{"ObservabilityAlertRule": true}

// legacyKind is an openchoreo.dev kind the control plane serves.
type legacyKind struct {
	Kind       string
	Plural     string
	Version    string
	Namespaced bool
	HasStatus  bool
}

func (k legacyKind) oldGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: openchoreov1alpha1.LegacyGroupVersion.Group, Version: k.Version, Kind: k.Kind}
}

func (k legacyKind) newGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: openchoreov1alpha1.GroupVersion.Group, Version: k.Version, Kind: k.Kind}
}

// legacyKinds returns the control plane kinds of the openchoreo.dev group, cluster-scoped
// ones first. It fails when one of them has no openriti.dev CRD.
func (m *Migrator) legacyKinds(ctx context.Context) ([]legacyKind, error) {
	crds := &apiextensionsv1.CustomResourceDefinitionList{}
	if err := m.cp.List(ctx, crds); err != nil {
		return nil, fmt.Errorf("list CRDs: %w", err)
	}
	newCRDs := map[string]apiextensionsv1.CustomResourceDefinition{}
	for _, crd := range crds.Items {
		if crd.Spec.Group == openchoreov1alpha1.GroupVersion.Group {
			newCRDs[crd.Spec.Names.Kind] = crd
		}
	}
	var kinds []legacyKind
	var missing []string
	for _, crd := range crds.Items {
		if crd.Spec.Group != openchoreov1alpha1.LegacyGroupVersion.Group || planeKinds[crd.Spec.Names.Kind] {
			continue
		}
		version := storageVersion(crd)
		newCRD, ok := newCRDs[crd.Spec.Names.Kind]
		if !ok || !servesVersion(newCRD, version) {
			missing = append(missing, crd.Spec.Names.Plural+"."+openchoreov1alpha1.GroupVersion.Group+"/"+version)
			continue
		}
		kinds = append(kinds, legacyKind{
			Kind:       crd.Spec.Names.Kind,
			Plural:     crd.Spec.Names.Plural,
			Version:    version,
			Namespaced: crd.Spec.Scope == apiextensionsv1.NamespaceScoped,
			HasStatus:  hasStatusSubresource(newCRD, version),
		})
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("the openriti.dev CRDs are not installed: %s; apply the CRDs of the OpenRiti control plane chart first",
			strings.Join(missing, ", "))
	}
	sort.SliceStable(kinds, func(i, j int) bool {
		if kinds[i].Namespaced != kinds[j].Namespaced {
			return !kinds[i].Namespaced
		}
		return kinds[i].Kind < kinds[j].Kind
	})
	return kinds, nil
}

func storageVersion(crd apiextensionsv1.CustomResourceDefinition) string {
	for _, v := range crd.Spec.Versions {
		if v.Storage {
			return v.Name
		}
	}
	return openchoreov1alpha1.LegacyGroupVersion.Version
}

func servesVersion(crd apiextensionsv1.CustomResourceDefinition, version string) bool {
	for _, v := range crd.Spec.Versions {
		if v.Name == version && v.Served {
			return true
		}
	}
	return false
}

func hasStatusSubresource(crd apiextensionsv1.CustomResourceDefinition, version string) bool {
	for _, v := range crd.Spec.Versions {
		if v.Name == version {
			return v.Subresources != nil && v.Subresources.Status != nil
		}
	}
	return false
}

func (m *Migrator) listLegacy(ctx context.Context, kind legacyKind) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(kind.oldGVK().GroupVersion().WithKind(kind.Kind + "List"))
	if err := m.cp.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list %s: %w", kind.Plural, err)
	}
	return list.Items, nil
}

func objectKey(obj client.Object) string {
	if obj.GetNamespace() == "" {
		return obj.GetName()
	}
	return obj.GetNamespace() + "/" + obj.GetName()
}

// CopyOptions tunes Copy.
type CopyOptions struct {
	// Force copies while the control plane is not frozen.
	Force bool
}

// Copy creates an openriti.dev copy of every openchoreo.dev object of the control plane. It
// can run again: an object that was copied is left as it is, and owner references are set
// again.
func (m *Migrator) Copy(ctx context.Context, opts CopyOptions) error {
	if err := m.checkFrozen(ctx, opts.Force); err != nil {
		return err
	}
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}

	objects := map[string][]unstructured.Unstructured{}
	var deleting []string
	for _, kind := range kinds {
		items, err := m.listLegacy(ctx, kind)
		if err != nil {
			return err
		}
		objects[kind.Kind] = items
		for i := range items {
			if items[i].GetDeletionTimestamp() != nil {
				deleting = append(deleting, kind.Kind+" "+objectKey(&items[i]))
			}
		}
	}
	if len(deleting) > 0 {
		return fmt.Errorf("objects are being deleted; let OpenChoreo finish deleting them before the migration, "+
			"or remove their finalizers: %s", strings.Join(deleting, ", "))
	}

	copies := map[types.UID]types.UID{}
	created, existing := 0, 0
	for _, kind := range kinds {
		for i := range objects[kind.Kind] {
			old := &objects[kind.Kind][i]
			newUID, wasCreated, err := m.copyObject(ctx, kind, old)
			if err != nil {
				return err
			}
			copies[old.GetUID()] = newUID
			if wasCreated {
				created++
			} else {
				existing++
			}
		}
		m.printf("%-40s %d", kind.Kind, len(objects[kind.Kind]))
	}
	m.printf("copied %d objects, %d were copied before", created, existing)

	for _, kind := range kinds {
		for i := range objects[kind.Kind] {
			if err := m.copyOwnerRefs(ctx, kind, &objects[kind.Kind][i], copies); err != nil {
				return err
			}
		}
	}
	if err := m.repointCoreOwnerRefs(ctx, copies); err != nil {
		return err
	}
	return m.labelControlPlaneNamespaces(ctx)
}

// checkFrozen fails unless the freeze policy is in place and the controller manager runs no
// pods, so that nothing changes an object after it is copied.
func (m *Migrator) checkFrozen(ctx context.Context, force bool) error {
	if force {
		return nil
	}
	frozen, err := m.frozen(ctx)
	if err != nil {
		return err
	}
	if !frozen {
		return fmt.Errorf("the control plane is not frozen; run the freeze command first")
	}
	dep := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: m.opts.ControlPlaneNamespace, Name: DefaultFreezeDeployments[0]}
	if err := m.cp.Get(ctx, key, dep); err == nil && ptr.Deref(dep.Spec.Replicas, 1) > 0 {
		return fmt.Errorf("deployment %s runs %d replicas; the controller manager must not run while objects are copied",
			key, ptr.Deref(dep.Spec.Replicas, 1))
	}
	return nil
}

// copyObject creates the copy of an object, with its status, unless it exists. It returns the
// copy's UID and whether it created it.
func (m *Migrator) copyObject(ctx context.Context, kind legacyKind, old *unstructured.Unstructured) (types.UID, bool, error) {
	desc := kind.Kind + " " + objectKey(old)
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(kind.newGVK())
	err := m.cp.Get(ctx, client.ObjectKey{Namespace: old.GetNamespace(), Name: old.GetName()}, current)
	switch {
	case err == nil:
		if current.GetAnnotations()[labels.AnnotationKeyLegacyUID] != string(old.GetUID()) {
			return "", false, fmt.Errorf("%s: an openriti.dev object of that name exists and is not a copy of it", desc)
		}
		return current.GetUID(), false, nil
	case !apierrors.IsNotFound(err):
		return "", false, fmt.Errorf("%s: %w", desc, err)
	}

	obj := translate(old)
	if m.opts.DryRun {
		return types.UID("dry-run-" + string(old.GetUID())), true, nil
	}
	status, hasStatus := obj.Object["status"].(map[string]any)
	if kind.HasStatus {
		delete(obj.Object, "status")
	}
	if err := m.cp.Create(ctx, obj, client.FieldOwner(FieldManager)); err != nil {
		return "", false, fmt.Errorf("create %s: %w", desc, err)
	}
	if kind.HasStatus && hasStatus && len(status) > 0 {
		rebaseObservedGenerations(status, old.GetGeneration(), obj.GetGeneration())
		obj.Object["status"] = status
		if err := m.cp.Status().Update(ctx, obj, client.FieldOwner(FieldManager)); err != nil {
			return "", false, fmt.Errorf("copy the status of %s: %w", desc, err)
		}
	}
	return obj.GetUID(), true, nil
}

// copyOwnerRefs sets the owner references of an object's copy.
func (m *Migrator) copyOwnerRefs(ctx context.Context, kind legacyKind, old *unstructured.Unstructured, copies map[types.UID]types.UID) error {
	if len(old.GetOwnerReferences()) == 0 {
		return nil
	}
	desc := kind.Kind + " " + objectKey(old)
	refs, missing := translateOwnerRefs(old, copies)
	for _, owner := range missing {
		m.printf("warning: %s: owner %s has no copy; the reference is dropped", desc, owner)
	}
	if m.opts.DryRun {
		return nil
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kind.newGVK())
	obj.SetNamespace(old.GetNamespace())
	obj.SetName(old.GetName())
	return m.patchOwnerRefs(ctx, obj, refs, desc)
}

func (m *Migrator) patchOwnerRefs(ctx context.Context, obj client.Object, refs []metav1.OwnerReference, desc string) error {
	if refs == nil {
		refs = []metav1.OwnerReference{}
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"ownerReferences": refs}})
	if err != nil {
		return err
	}
	if err := m.cp.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
		return fmt.Errorf("set the owner references of %s: %w", desc, err)
	}
	return nil
}

// coreOwnedKinds are the core kinds the controllers create in control plane namespaces with
// an openchoreo.dev owner.
var coreOwnedKinds = []schema.GroupVersionKind{
	corev1.SchemeGroupVersion.WithKind("Secret"),
	corev1.SchemeGroupVersion.WithKind("ConfigMap"),
	corev1.SchemeGroupVersion.WithKind("ServiceAccount"),
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "Role"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"},
}

// repointCoreOwnerRefs points the owner references of core objects in control plane
// namespaces at the copies of their openchoreo.dev owners, so that they are not collected
// with the old objects, and go with the new ones.
func (m *Migrator) repointCoreOwnerRefs(ctx context.Context, copies map[types.UID]types.UID) error {
	namespaces, err := m.controlPlaneNamespaces(ctx)
	if err != nil {
		return err
	}
	repointed := 0
	for _, ns := range namespaces {
		for _, gvk := range coreOwnedKinds {
			list := &metav1.PartialObjectMetadataList{}
			list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
			if err := m.cp.List(ctx, list, client.InNamespace(ns.Name)); err != nil {
				return fmt.Errorf("list %s in %s: %w", gvk.Kind, ns.Name, err)
			}
			for i := range list.Items {
				item := &list.Items[i]
				if !hasLegacyOwner(item.GetOwnerReferences()) {
					continue
				}
				old := &unstructured.Unstructured{}
				old.SetOwnerReferences(item.GetOwnerReferences())
				refs, missing := translateOwnerRefs(old, copies)
				desc := gvk.Kind + " " + objectKey(item)
				for _, owner := range missing {
					m.printf("warning: %s: owner %s has no copy; the reference is dropped", desc, owner)
				}
				repointed++
				if m.opts.DryRun {
					continue
				}
				item.SetGroupVersionKind(gvk)
				if err := m.patchOwnerRefs(ctx, item, refs, desc); err != nil {
					return err
				}
			}
		}
	}
	m.printf("pointed the owner references of %d core objects at the copies", repointed)
	return nil
}

func hasLegacyOwner(refs []metav1.OwnerReference) bool {
	for _, ref := range refs {
		if gv, err := schema.ParseGroupVersion(ref.APIVersion); err == nil && gv.Group == openchoreov1alpha1.LegacyGroupVersion.Group {
			return true
		}
	}
	return false
}

// controlPlaneNamespaces returns the namespaces labeled as control plane namespaces under
// either key.
func (m *Migrator) controlPlaneNamespaces(ctx context.Context) ([]corev1.Namespace, error) {
	list := &corev1.NamespaceList{}
	if err := m.cp.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	var out []corev1.Namespace
	for _, ns := range list.Items {
		if labels.Get(ns.Labels, labels.LabelKeyControlPlaneNamespace) == labels.LabelValueTrue {
			out = append(out, ns)
		}
	}
	return out, nil
}

// labelControlPlaneNamespaces adds the openriti.dev keys of the openchoreo.dev labels of the
// control plane namespaces, and keeps the old ones.
func (m *Migrator) labelControlPlaneNamespaces(ctx context.Context) error {
	namespaces, err := m.controlPlaneNamespaces(ctx)
	if err != nil {
		return err
	}
	for i := range namespaces {
		ns := &namespaces[i]
		add := map[string]string{}
		for k, v := range ns.Labels {
			if labels.IsLegacy(k) {
				if _, ok := ns.Labels[labels.Canonical(k)]; !ok {
					add[labels.Canonical(k)] = v
				}
			}
		}
		if len(add) == 0 {
			continue
		}
		m.printf("labeling control plane namespace %s with the openriti.dev keys", ns.Name)
		if m.opts.DryRun {
			continue
		}
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": add}})
		if err != nil {
			return err
		}
		if err := m.cp.Patch(ctx, ns, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("label namespace %s: %w", ns.Name, err)
		}
	}
	return nil
}
