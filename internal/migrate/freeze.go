// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"fmt"
	"strconv"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

const (
	// FreezePolicyName names the ValidatingAdmissionPolicy and its binding that make the
	// openchoreo.dev resources read-only.
	FreezePolicyName = "openriti-migrate-freeze"
	// annotationReplicas records the replicas a frozen Deployment had.
	annotationReplicas = "openriti.dev/migrate-replicas"
)

// DefaultFreezeDeployments are the control plane Deployments that write openchoreo.dev
// resources: the controller manager and the API server.
var DefaultFreezeDeployments = []string{"controller-manager", "openchoreo-api"}

// freezePolicy denies every write to openchoreo.dev resources. ObservabilityAlertRules are
// left out: they live on the observability plane, and legacy-phase releases still apply them.
func freezePolicy() (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	ops := []admissionregistrationv1.OperationType{
		admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete,
	}
	rule := func(resources ...string) admissionregistrationv1.NamedRuleWithOperations {
		return admissionregistrationv1.NamedRuleWithOperations{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: ops,
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{openchoreov1alpha1.LegacyGroupVersion.Group},
					APIVersions: []string{"*"},
					Resources:   resources,
				},
			},
		}
	}
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: FreezePolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules:        []admissionregistrationv1.NamedRuleWithOperations{rule("*/*")},
				ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{rule("observabilityalertrules", "observabilityalertrules/*")},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "false",
				Message: "openchoreo.dev resources are read-only while the control plane is migrated to OpenRiti; " +
					"write the openriti.dev resources instead",
			}},
		},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: FreezePolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        FreezePolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	return policy, binding
}

// Freeze stops the writers of openchoreo.dev resources: it scales the given control plane
// Deployments to zero, remembering their replicas, waits for their pods to go, and makes the
// openchoreo.dev resources read-only.
func (m *Migrator) Freeze(ctx context.Context, deployments []string) error {
	for _, name := range deployments {
		dep := &appsv1.Deployment{}
		key := client.ObjectKey{Namespace: m.opts.ControlPlaneNamespace, Name: name}
		if err := m.cp.Get(ctx, key, dep); err != nil {
			if apierrors.IsNotFound(err) {
				m.printf("deployment %s not found, skipped", key)
				continue
			}
			return fmt.Errorf("deployment %s: %w", key, err)
		}
		replicas := ptr.Deref(dep.Spec.Replicas, 1)
		if replicas == 0 {
			m.printf("deployment %s is already scaled to zero", key)
			continue
		}
		m.printf("scaling deployment %s from %d to 0", key, replicas)
		if m.opts.DryRun {
			continue
		}
		patch := client.MergeFrom(dep.DeepCopy())
		if dep.Annotations == nil {
			dep.Annotations = map[string]string{}
		}
		dep.Annotations[annotationReplicas] = strconv.Itoa(int(replicas))
		dep.Spec.Replicas = ptr.To[int32](0)
		if err := m.cp.Patch(ctx, dep, patch, client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("scale deployment %s: %w", key, err)
		}
	}
	if !m.opts.DryRun {
		for _, name := range deployments {
			if err := m.waitNoPods(ctx, name); err != nil {
				return err
			}
		}
	}

	policy, binding := freezePolicy()
	m.printf("making openchoreo.dev resources read-only with ValidatingAdmissionPolicy %s", FreezePolicyName)
	if m.opts.DryRun {
		return nil
	}
	for _, obj := range []client.Object{policy, binding} {
		if err := m.cp.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

// waitNoPods waits until a Deployment has no pods left.
func (m *Migrator) waitNoPods(ctx context.Context, name string) error {
	dep := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: m.opts.ControlPlaneNamespace, Name: name}
	if err := m.cp.Get(ctx, key, dep); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return fmt.Errorf("deployment %s selector: %w", key, err)
	}
	return m.wait(ctx, "the pods of deployment "+key.String()+" to stop", func(ctx context.Context) (bool, error) {
		pods := &corev1.PodList{}
		if err := m.cp.List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return false, err
		}
		return len(pods.Items) == 0, nil
	})
}

// Unfreeze undoes Freeze: it removes the policy and scales the Deployments back to the
// replicas they had. It is the way back to OpenChoreo before the control plane is upgraded.
func (m *Migrator) Unfreeze(ctx context.Context, deployments []string) error {
	if err := m.removeFreezePolicy(ctx); err != nil {
		return err
	}
	for _, name := range deployments {
		dep := &appsv1.Deployment{}
		key := client.ObjectKey{Namespace: m.opts.ControlPlaneNamespace, Name: name}
		if err := m.cp.Get(ctx, key, dep); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("deployment %s: %w", key, err)
		}
		recorded, ok := dep.Annotations[annotationReplicas]
		if !ok {
			continue
		}
		replicas, err := strconv.ParseInt(recorded, 10, 32)
		if err != nil {
			return fmt.Errorf("deployment %s: annotation %s: %w", key, annotationReplicas, err)
		}
		m.printf("scaling deployment %s back to %d", key, replicas)
		if m.opts.DryRun {
			continue
		}
		patch := client.MergeFrom(dep.DeepCopy())
		delete(dep.Annotations, annotationReplicas)
		dep.Spec.Replicas = ptr.To(int32(replicas))
		if err := m.cp.Patch(ctx, dep, patch, client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("scale deployment %s: %w", key, err)
		}
	}
	return nil
}

func (m *Migrator) removeFreezePolicy(ctx context.Context) error {
	policy, binding := freezePolicy()
	m.printf("removing ValidatingAdmissionPolicy %s", FreezePolicyName)
	if m.opts.DryRun {
		return nil
	}
	for _, obj := range []client.Object{binding, policy} {
		if err := m.cp.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

// removeLegacyWebhooks deletes the admission webhook configurations whose rules match only
// openchoreo.dev objects. Once the old controller stops, they reject every change to those
// objects, including the removal of their finalizers.
func (m *Migrator) removeLegacyWebhooks(ctx context.Context) error {
	mutating := &admissionregistrationv1.MutatingWebhookConfigurationList{}
	if err := m.cp.List(ctx, mutating); err != nil {
		return err
	}
	validating := &admissionregistrationv1.ValidatingWebhookConfigurationList{}
	if err := m.cp.List(ctx, validating); err != nil {
		return err
	}
	type webhooks struct {
		kind string
		obj  client.Object
	}
	var legacy []webhooks
	for i := range mutating.Items {
		var rules []admissionregistrationv1.RuleWithOperations
		for _, w := range mutating.Items[i].Webhooks {
			rules = append(rules, w.Rules...)
		}
		if onlyLegacyGroup(rules) {
			legacy = append(legacy, webhooks{"MutatingWebhookConfiguration", &mutating.Items[i]})
		}
	}
	for i := range validating.Items {
		var rules []admissionregistrationv1.RuleWithOperations
		for _, w := range validating.Items[i].Webhooks {
			rules = append(rules, w.Rules...)
		}
		if onlyLegacyGroup(rules) {
			legacy = append(legacy, webhooks{"ValidatingWebhookConfiguration", &validating.Items[i]})
		}
	}
	for _, w := range legacy {
		m.printf("removing %s %s", w.kind, w.obj.GetName())
		if m.opts.DryRun {
			continue
		}
		if err := m.cp.Delete(ctx, w.obj); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s %s: %w", w.kind, w.obj.GetName(), err)
		}
	}
	return nil
}

// onlyLegacyGroup reports whether there are rules and all of them match only the openchoreo.dev group.
func onlyLegacyGroup(rules []admissionregistrationv1.RuleWithOperations) bool {
	if len(rules) == 0 {
		return false
	}
	for _, rule := range rules {
		if len(rule.APIGroups) == 0 {
			return false
		}
		for _, group := range rule.APIGroups {
			if group != openchoreov1alpha1.LegacyGroupVersion.Group {
				return false
			}
		}
	}
	return true
}

// frozen reports whether the freeze policy is in place.
func (m *Migrator) frozen(ctx context.Context) (bool, error) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	err := m.cp.Get(ctx, client.ObjectKey{Name: FreezePolicyName}, policy)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}
