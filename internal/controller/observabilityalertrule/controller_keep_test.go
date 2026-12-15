// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package observabilityalertrule

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

func TestFinalizeKeepsBackendRuleWhenTakenOver(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	t.Setenv("OBSERVER_INTERNAL_ENDPOINT", backend.URL)

	scheme := runtime.NewScheme()
	require.NoError(t, openchoreov1alpha1.AddToScheme(scheme))
	now := metav1.Now()
	rule := &openchoreov1alpha1.ObservabilityAlertRule{ObjectMeta: metav1.ObjectMeta{
		Name: "high-latency", Namespace: "dp-default-app-development",
		Finalizers:        []string{AlertRuleCleanupFinalizer},
		Annotations:       map[string]string{AnnotationKeepBackendRule: ""},
		DeletionTimestamp: &now,
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rule).Build()
	r := &Reconciler{Client: c, Scheme: scheme, httpClient: backend.Client()}

	_, err := r.finalize(ctx, rule)
	require.NoError(t, err)
	assert.Zero(t, calls.Load(), "the backend is not called")
	err = c.Get(ctx, client.ObjectKeyFromObject(rule), &openchoreov1alpha1.ObservabilityAlertRule{})
	assert.True(t, apierrors.IsNotFound(err), "the finalizer is removed, so the rule is gone")
}
