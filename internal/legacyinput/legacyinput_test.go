// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package legacyinput

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTranslate(t *testing.T) {
	obj := map[string]any{
		"apiVersion": "openchoreo.dev/v1alpha1",
		"kind":       "Component",
		"metadata": map[string]any{
			"name": "web",
			"labels": map[string]any{
				"app":                    "web",
				"openchoreo.dev/project": "default",
			},
			"annotations": map[string]any{
				"openchoreo.dev/display-name": "Old",
				"openriti.dev/display-name":   "New",
			},
		},
	}
	warnings := Translate(obj)
	assert.Equal(t, "openriti.dev/v1alpha1", obj["apiVersion"])
	md := obj["metadata"].(map[string]any)
	assert.Equal(t, map[string]any{"app": "web", "openriti.dev/project": "default"}, md["labels"])
	assert.Equal(t, map[string]any{"openriti.dev/display-name": "New"}, md["annotations"], "the openriti.dev value wins")
	assert.Equal(t, []string{
		"apiVersion openchoreo.dev/v1alpha1 is deprecated, translated to openriti.dev/v1alpha1",
		"label openchoreo.dev/project is deprecated, translated to openriti.dev/project",
		"annotation openchoreo.dev/display-name is deprecated, translated to openriti.dev/display-name",
	}, warnings)
}

func TestTranslateLeavesOtherInputAlone(t *testing.T) {
	obj := map[string]any{"apiVersion": "apps/v1", "metadata": map[string]any{"labels": map[string]any{"a": "b"}}}
	assert.Empty(t, Translate(obj))
	assert.Equal(t, "apps/v1", obj["apiVersion"])
	assert.False(t, IsLegacyAPIVersion("openriti.dev/v1alpha1"))
	assert.True(t, IsLegacyAPIVersion("openchoreo.dev/v1alpha1"))
}
