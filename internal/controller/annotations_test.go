// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestInjectRestartedAt(t *testing.T) {
	deployment := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{"openriti.dev/dp-resource-hash": "abc"},
		}}},
	}
	require.NoError(t, InjectRestartedAt(deployment, AnnotationKeyRestartedAt, "t1"))
	annotations, _, _ := unstructured.NestedStringMap(deployment, "spec", "template", "metadata", "annotations")
	assert.Equal(t, map[string]string{"openriti.dev/dp-resource-hash": "abc", AnnotationKeyRestartedAt: "t1"}, annotations)

	bare := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment"}
	require.NoError(t, InjectRestartedAt(bare, "openchoreo.dev/restartedAt", "t2"))
	annotations, _, _ = unstructured.NestedStringMap(bare, "spec", "template", "metadata", "annotations")
	assert.Equal(t, map[string]string{"openchoreo.dev/restartedAt": "t2"}, annotations)

	statefulSet := map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet"}
	require.NoError(t, InjectRestartedAt(statefulSet, AnnotationKeyRestartedAt, "t3"))
	assert.NotContains(t, statefulSet, "spec", "only Deployments are restarted")

	malformed := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{"count": int64(1)},
		}}},
	}
	assert.Error(t, InjectRestartedAt(malformed, AnnotationKeyRestartedAt, "t4"))
}
