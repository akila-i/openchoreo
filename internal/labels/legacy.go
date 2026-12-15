// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package labels

import (
	"strings"
	"sync/atomic"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// KeyPrefix is the prefix of every OpenRiti label, annotation and finalizer key.
	KeyPrefix = "openriti.dev/"
	// LegacyKeyPrefix is the prefix OpenChoreo used for the same keys.
	LegacyKeyPrefix = "openchoreo.dev/"

	// AnnotationKeyLegacyUID holds the UID an object had as an openchoreo.dev object, before the
	// migration copied it to openriti.dev. Controllers render it wherever they rendered the UID,
	// so the data plane objects and observability data of migrated objects keep their identity.
	AnnotationKeyLegacyUID = "openriti.dev/legacy-uid"

	// LabelKeyLabelMigrationPhase sets the label migration phase of a binding. Its
	// RenderedReleases carry a copy, naming the phase they were rendered in. See the
	// labelphase package.
	LabelKeyLabelMigrationPhase = "openriti.dev/label-migration-phase"
)

// LegacyKeysFlag is the command line flag that sets SetLegacyKeys in the binaries that write or
// match labels on the planes.
const LegacyKeysFlag = "legacy-label-keys"

// LegacyKeysUsage is the help text of LegacyKeysFlag.
const LegacyKeysUsage = "Also write, and match on, the openchoreo.dev label keys. Set on an install " +
	"migrated from OpenChoreo until the migration's final step."

// legacyKeys is set on an install migrated from OpenChoreo.
var legacyKeys atomic.Bool

// SetLegacyKeys sets whether this install also writes, and matches on, the openchoreo.dev keys
// OpenChoreo used. It is on for an install migrated from OpenChoreo until the migration's final
// step, and off on a fresh install.
func SetLegacyKeys(on bool) {
	legacyKeys.Store(on)
}

// LegacyKeys reports whether this install also writes, and matches on, the openchoreo.dev keys.
func LegacyKeys() bool {
	return legacyKeys.Load()
}

// SelectorKey returns the key to select plane objects on: the openchoreo.dev key while the
// install writes the legacy keys, which every object it labeled carries, else the openriti.dev
// key.
func SelectorKey(key string) string {
	if LegacyKeys() {
		return Legacy(key)
	}
	return key
}

// Legacy returns the openchoreo.dev key of an openriti.dev key. Other keys are returned as is.
func Legacy(key string) string {
	if rest, ok := strings.CutPrefix(key, KeyPrefix); ok {
		return LegacyKeyPrefix + rest
	}
	return key
}

// Canonical returns the openriti.dev key of an openchoreo.dev key. Other keys are returned as is.
func Canonical(key string) string {
	if rest, ok := strings.CutPrefix(key, LegacyKeyPrefix); ok {
		return KeyPrefix + rest
	}
	return key
}

// IsLegacy reports whether key is an openchoreo.dev key.
func IsLegacy(key string) bool {
	return strings.HasPrefix(key, LegacyKeyPrefix)
}

// Get returns the value of an openriti.dev key, or of its openchoreo.dev key when the map
// doesn't hold it.
func Get(m map[string]string, key string) string {
	v, _ := Lookup(m, key)
	return v
}

// Lookup is Get that also reports whether either key is present.
func Lookup(m map[string]string, key string) (string, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	if legacy := Legacy(key); legacy != key {
		v, ok := m[legacy]
		return v, ok
	}
	return "", false
}

// Has reports whether the map holds an openriti.dev key or its openchoreo.dev key.
func Has(m map[string]string, key string) bool {
	_, ok := Lookup(m, key)
	return ok
}

// WithLegacy returns a copy of m in which, while the install writes the legacy keys, every
// openriti.dev key also has its openchoreo.dev key. Objects written to a plane of a migrated
// install carry both, so that the selectors of OpenChoreo and of observability modules that
// match the old keys keep matching.
func WithLegacy(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	if !LegacyKeys() {
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	out := make(map[string]string, len(m)*2)
	for k, v := range m {
		out[k] = v
	}
	for k, v := range m {
		if legacy := Legacy(k); legacy != k {
			if _, ok := out[legacy]; !ok {
				out[legacy] = v
			}
		}
	}
	return out
}

// ToLegacy returns a copy of m with every openriti.dev key replaced by its openchoreo.dev key.
func ToLegacy(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[Legacy(k)] = v
	}
	return out
}

// ToCanonical returns a copy of m with every openchoreo.dev key replaced by its openriti.dev key.
// A value under the openriti.dev key wins over one under the openchoreo.dev key.
func ToCanonical(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if IsLegacy(k) {
			if _, ok := m[Canonical(k)]; ok {
				continue
			}
		}
		out[Canonical(k)] = v
	}
	return out
}

// EffectiveUID returns the UID that identifies an object outside the control plane: the UID it
// had as an openchoreo.dev object when it was migrated, else its own.
func EffectiveUID(obj metav1.Object) types.UID {
	if legacy := obj.GetAnnotations()[AnnotationKeyLegacyUID]; legacy != "" {
		return types.UID(legacy)
	}
	return obj.GetUID()
}
