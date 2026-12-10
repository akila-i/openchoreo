// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestModuleValuesRenamesDefaultsThatNameMovedNamespaces(t *testing.T) {
	user := map[string]any{"auditLogs": map[string]any{"enabled": true}}
	all := map[string]any{
		"auditLogs": map[string]any{
			"enabled": true,
			"producers": []any{
				map[string]any{"container": "api-server", "namespace": "openchoreo-control-plane", "producer": "openchoreo-api"},
				map[string]any{"container": "observer", "namespace": "openchoreo-observability-plane", "producer": "observer"},
			},
		},
		"adapter":   map[string]any{"observerUrl": "http://observer-internal.openchoreo-observability-plane:8081", "port": int64(9098)},
		"untouched": "openchoreo-control-plane-extra",
	}
	got := newRenamer(DefaultNamespaces, false).moduleValues(user, all)
	assert.Equal(t, map[string]any{
		"auditLogs": map[string]any{
			"enabled": true,
			"producers": []any{
				map[string]any{"container": "api-server", "namespace": "openriti-control-plane", "producer": "openchoreo-api"},
				map[string]any{"container": "observer", "namespace": "openriti-observability-plane", "producer": "observer"},
			},
		},
		"adapter": map[string]any{"observerUrl": "http://observer-internal.openriti-observability-plane:8081"},
	}, got)
}

func TestPlaneValuesRenameKeysImagesAndNames(t *testing.T) {
	values := map[string]any{
		"fullnameOverride": "openchoreo",
		"openchoreoApi": map[string]any{
			"image":  map[string]any{"repository": "cr.openchoreo.dev/openchoreo/openchoreo-api"},
			"config": map[string]any{"server": map[string]any{"publicUrl": "http://api.openchoreo.localhost:8080"}},
		},
		"backstage": map[string]any{
			"image":    map[string]any{"repository": "ghcr.io/openchoreo/openchoreo-ui"},
			"clientId": "openchoreo-backstage-client",
		},
		"rca": map[string]any{
			"name":             "openchoreo-rca-agent",
			"openchoreoApiUrl": "http://openchoreo-api.openchoreo-control-plane.svc.cluster.local:8080",
		},
		"audience": "openchoreo-api:remote-connect",
		"internal": "http://openchoreo-api:8080",
	}
	got := newRenamer(DefaultNamespaces, true).value(values)
	assert.Equal(t, map[string]any{
		"fullnameOverride": "openriti",
		"openritiApi": map[string]any{
			"image":  map[string]any{"repository": "ghcr.io/openriti/openriti-api"},
			"config": map[string]any{"server": map[string]any{"publicUrl": "http://api.openchoreo.localhost:8080"}},
		},
		"backstage": map[string]any{
			"image":    map[string]any{"repository": "ghcr.io/openriti/openriti-ui"},
			"clientId": "openchoreo-backstage-client",
		},
		"rca": map[string]any{
			"name":           "openriti-rca-agent",
			"openritiApiUrl": "http://openriti-api.openriti-control-plane.svc.cluster.local:8080",
		},
		"audience": "openchoreo-api:remote-connect",
		"internal": "http://openriti-api:8080",
	}, got)
}

func TestRenamerReplacesAdjacentNamespaces(t *testing.T) {
	r := newRenamer(DefaultNamespaces, false)
	assert.Equal(t, "openriti-control-plane,openriti-data-plane", r.str("openchoreo-control-plane,openchoreo-data-plane"))
}

func TestCarriedClaimName(t *testing.T) {
	plane := &helmRelease{Name: "openchoreo-observability-plane"}
	claim := func(name, release string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: name, Annotations: map[string]string{helmReleaseName: release},
		}}
	}
	assert.Equal(t, "openriti-rca-agent-data", carriedClaimName(claim("openchoreo-rca-agent-data", plane.Name), plane))
	assert.Equal(t, "observer-alerts-data", carriedClaimName(claim("observer-alerts-data", plane.Name), plane))
	assert.Equal(t, "openchoreo-x", carriedClaimName(claim("openchoreo-x", "observability-logs-opensearch"), plane))
	assert.Equal(t, "openchoreo-x", carriedClaimName(claim("openchoreo-x", ""), nil))
}
