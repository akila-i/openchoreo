// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package renderedrelease

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

func TestReconcileLeavesHeldReleaseAlone(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openchoreov1alpha1.AddToScheme(scheme))

	newRelease := func(annotations map[string]string) *openchoreov1alpha1.RenderedRelease {
		return &openchoreov1alpha1.RenderedRelease{
			ObjectMeta: metav1.ObjectMeta{
				Name: "api-development", Namespace: "default",
				Finalizers:  []string{DataPlaneCleanupFinalizer},
				Annotations: annotations,
			},
			// The environment does not exist, so a release that is not held fails to reach its plane.
			Spec: openchoreov1alpha1.RenderedReleaseSpec{EnvironmentName: "development"},
		}
	}
	reconcile := func(rr *openchoreov1alpha1.RenderedRelease) (ctrl.Result, error) {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rr).WithStatusSubresource(rr).Build()
		r := &Reconciler{Client: c, Scheme: scheme}
		return r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rr)})
	}

	_, err := reconcile(newRelease(nil))
	require.Error(t, err, "a release that is not held goes to its plane")
	assert.Contains(t, err.Error(), "environment")

	result, err := reconcile(newRelease(map[string]string{HoldAnnotation: "openriti-migrate gateways"}))
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result, "a held release is not requeued: lifting the hold brings it back")
}
