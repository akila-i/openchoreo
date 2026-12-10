// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package legacyinput translates objects written for OpenChoreo, in the openchoreo.dev group and
// with openchoreo.dev label and annotation keys, to their OpenRiti form. The API server and occ
// accept such input, translate it and warn about it.
package legacyinput

import (
	"fmt"
	"sort"
	"strings"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// TranslateAPIVersion returns the openriti.dev form of an openchoreo.dev apiVersion, and whether
// it was one.
func TranslateAPIVersion(apiVersion string) (string, bool) {
	group, version, found := strings.Cut(apiVersion, "/")
	if !found || group != openchoreov1alpha1.LegacyGroupVersion.Group {
		return apiVersion, false
	}
	return openchoreov1alpha1.GroupVersion.Group + "/" + version, true
}

// IsLegacyAPIVersion reports whether an apiVersion is in the openchoreo.dev group.
func IsLegacyAPIVersion(apiVersion string) bool {
	_, legacy := TranslateAPIVersion(apiVersion)
	return legacy
}

// Translate rewrites, in place, the apiVersion of an object and the openchoreo.dev keys of its
// labels and annotations. It returns a warning for each thing it translated.
func Translate(obj map[string]any) []string {
	var warnings []string
	if apiVersion, ok := obj["apiVersion"].(string); ok {
		if translated, legacy := TranslateAPIVersion(apiVersion); legacy {
			obj["apiVersion"] = translated
			warnings = append(warnings, fmt.Sprintf("apiVersion %s is deprecated, translated to %s", apiVersion, translated))
		}
	}
	metadata, ok := obj["metadata"].(map[string]any)
	if !ok {
		return warnings
	}
	for _, field := range []string{"labels", "annotations"} {
		m, ok := metadata[field].(map[string]any)
		if !ok {
			continue
		}
		var translated []string
		out := make(map[string]any, len(m))
		for k, v := range m {
			if !labels.IsLegacy(k) {
				out[k] = v
				continue
			}
			canonical := labels.Canonical(k)
			if _, exists := m[canonical]; !exists {
				out[canonical] = v
			}
			translated = append(translated, k)
		}
		if len(translated) == 0 {
			continue
		}
		sort.Strings(translated)
		metadata[field] = out
		singular := strings.TrimSuffix(field, "s")
		for _, k := range translated {
			warnings = append(warnings, fmt.Sprintf("%s %s is deprecated, translated to %s", singular, k, labels.Canonical(k)))
		}
	}
	return warnings
}
