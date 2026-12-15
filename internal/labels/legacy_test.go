// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package labels

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLegacyKeysSwitch(t *testing.T) {
	in := map[string]string{"openriti.dev/component": "web", "app": "web"}

	assert.False(t, LegacyKeys())
	assert.Equal(t, in, WithLegacy(in))
	assert.Equal(t, "openriti.dev/component", SelectorKey("openriti.dev/component"))

	SetLegacyKeys(true)
	t.Cleanup(func() { SetLegacyKeys(false) })
	assert.Equal(t, map[string]string{
		"openriti.dev/component":   "web",
		"openchoreo.dev/component": "web",
		"app":                      "web",
	}, WithLegacy(in))
	assert.Equal(t, "openchoreo.dev/component", SelectorKey("openriti.dev/component"))
	assert.Equal(t, "app", SelectorKey("app"))
	assert.Nil(t, WithLegacy(nil))
}
