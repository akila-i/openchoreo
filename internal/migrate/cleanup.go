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
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labelphase"
)

// CleanupOptions tunes Cleanup.
type CleanupOptions struct {
	// Planes also removes the openchoreo.dev ObservabilityAlertRule CRD from the observability
	// planes. Every binding must have left the legacy phase, since legacy-phase releases apply
	// alert rules of that group.
	Planes bool
	// Force removes the old objects although some have no copy.
	Force bool
	// Releases uninstalls the releases left in the relocated namespaces and deletes them.
	Releases bool
}

// Cleanup removes the openchoreo.dev objects and CRDs of the control plane once the copies
// took over. The objects' finalizers are removed first, so that nothing acts on their
// deletion, and they are deleted with their dependents orphaned.
func (m *Migrator) Cleanup(ctx context.Context, opts CleanupOptions) error {
	if !opts.Force {
		if err := m.verifyCopies(ctx); err != nil {
			return err
		}
	}
	if err := m.removeFreezePolicy(ctx); err != nil {
		return err
	}
	if err := m.removeLegacyWebhooks(ctx); err != nil {
		return err
	}
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}
	for _, kind := range kinds {
		items, err := m.listLegacy(ctx, kind)
		if err != nil {
			return err
		}
		for i := range items {
			if err := m.removeLegacyObject(ctx, m.cp, &items[i]); err != nil {
				return fmt.Errorf("%s %s: %w", kind.Kind, objectKey(&items[i]), err)
			}
		}
		m.printf("removed %d %s", len(items), kind.Plural+"."+openchoreov1alpha1.LegacyGroupVersion.Group)
	}
	for _, kind := range kinds {
		if err := m.deleteCRD(ctx, m.cp, kind.Plural+"."+openchoreov1alpha1.LegacyGroupVersion.Group); err != nil {
			return err
		}
	}
	if opts.Planes {
		if err := m.cleanupPlanes(ctx); err != nil {
			return err
		}
	}
	if opts.Releases {
		return m.cleanupRelocated(ctx)
	}
	return nil
}

// cleanupRelocated uninstalls the releases of the relocated namespaces and deletes them. The
// old control plane namespace stays while an agent outside the relocated namespaces, such as
// the workflow plane's, still connects to its cluster gateway.
func (m *Migrator) cleanupRelocated(ctx context.Context) error {
	moved, err := m.relocatedNamespaces(ctx)
	if err != nil {
		return err
	}
	froms := make([]string, 0, len(moved))
	for from := range moved {
		froms = append(froms, from)
	}
	sort.Slice(froms, func(i, j int) bool {
		if (froms[i] == m.opts.ControlPlaneNamespace) != (froms[j] == m.opts.ControlPlaneNamespace) {
			return froms[j] == m.opts.ControlPlaneNamespace
		}
		return froms[i] < froms[j]
	})
	helm := m.helm()
	for _, from := range froms {
		if from == m.opts.ControlPlaneNamespace {
			left, err := m.agentsOutside(ctx, moved)
			if err != nil {
				return err
			}
			if len(left) > 0 {
				m.printf("kept %s: the cluster agents in %s still connect to it", from, strings.Join(left, ", "))
				continue
			}
		}
		releases, err := helm.releases(ctx, from)
		if err != nil {
			return err
		}
		for _, r := range releases {
			m.printf("uninstalling release %s/%s", from, r.Name)
			if m.opts.DryRun {
				continue
			}
			if err := helm.uninstall(ctx, r); err != nil {
				return err
			}
		}
		m.printf("deleting namespace %s", from)
		if m.opts.DryRun {
			continue
		}
		if err := client.IgnoreNotFound(m.cp.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: from}})); err != nil {
			return err
		}
	}
	return nil
}

// agentsOutside lists the namespaces, other than the relocated ones and their replacements,
// that run a cluster agent.
func (m *Migrator) agentsOutside(ctx context.Context, moved map[string]string) ([]string, error) {
	known := map[string]bool{}
	for from, to := range moved {
		known[from], known[to] = true, true
	}
	list := &appsv1.DeploymentList{}
	if err := m.cp.List(ctx, list, client.MatchingLabels{labelComponent: "cluster-agent"}); err != nil {
		return nil, err
	}
	var out []string
	for _, d := range list.Items {
		if !known[d.Namespace] {
			out = append(out, d.Namespace)
		}
	}
	sort.Strings(out)
	return out, nil
}

// verifyCopies fails when an old object has no copy.
func (m *Migrator) verifyCopies(ctx context.Context) error {
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}
	var missing []string
	for _, kind := range kinds {
		items, err := m.listLegacy(ctx, kind)
		if err != nil {
			return err
		}
		for i := range items {
			current := &unstructured.Unstructured{}
			current.SetGroupVersionKind(kind.newGVK())
			err := m.cp.Get(ctx, client.ObjectKeyFromObject(&items[i]), current)
			if apierrors.IsNotFound(err) {
				missing = append(missing, kind.Kind+" "+objectKey(&items[i]))
				continue
			}
			if err != nil {
				return err
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("objects have no copy, run copy again first: %s", strings.Join(missing, ", "))
	}
	return nil
}

// removeLegacyObject removes the finalizers of an old object and deletes it, orphaning its
// dependents.
func (m *Migrator) removeLegacyObject(ctx context.Context, c client.Client, obj *unstructured.Unstructured) error {
	if m.opts.DryRun {
		return nil
	}
	if len(obj.GetFinalizers()) > 0 {
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"finalizers": nil}})
		if err != nil {
			return err
		}
		if err := c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("remove finalizers: %w", err)
		}
	}
	if obj.GetDeletionTimestamp() != nil {
		return nil
	}
	if err := c.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationOrphan)); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete: %w", err)
	}
	return nil
}

func (m *Migrator) deleteCRD(ctx context.Context, c client.Client, name string) error {
	m.printf("deleting CRD %s", name)
	if m.opts.DryRun {
		return nil
	}
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := c.Delete(ctx, crd); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete CRD %s: %w", name, err)
	}
	return nil
}

// cleanupPlanes removes the openchoreo.dev ObservabilityAlertRules and their CRD from the
// observability planes the environments use.
func (m *Migrator) cleanupPlanes(ctx context.Context) error {
	bindings, err := m.selectBindings(ctx, PromoteOptions{})
	if err != nil {
		return err
	}
	var legacy []string
	planes := map[string]client.Client{}
	for _, b := range bindings {
		if labelphase.Of(b.obj) == labelphase.Legacy {
			legacy = append(legacy, b.String())
		}
		releases, err := m.releasesOf(ctx, b)
		if err != nil {
			return err
		}
		for _, rr := range releases {
			if rr.Spec.TargetPlane != targetPlaneObservability {
				continue
			}
			c, key, err := m.releaseClient(ctx, rr)
			if err != nil {
				return err
			}
			planes[key] = c
		}
	}
	if len(legacy) > 0 {
		return fmt.Errorf("bindings are still in the legacy phase, and apply openchoreo.dev alert rules: %s", strings.Join(legacy, ", "))
	}
	gvk := openchoreov1alpha1.LegacyGroupVersion.WithKind("ObservabilityAlertRuleList")
	for key, c := range planes {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk)
		if err := c.List(ctx, list); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list alert rules on %s: %w", key, err)
		}
		for i := range list.Items {
			if err := m.removeLegacyObject(ctx, c, &list.Items[i]); err != nil {
				return fmt.Errorf("ObservabilityAlertRule %s on %s: %w", objectKey(&list.Items[i]), key, err)
			}
		}
		m.printf("removed %d openchoreo.dev alert rules on %s", len(list.Items), key)
		if err := m.deleteCRD(ctx, c, "observabilityalertrules."+openchoreov1alpha1.LegacyGroupVersion.Group); err != nil {
			return err
		}
	}
	return nil
}
