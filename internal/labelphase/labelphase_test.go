// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package labelphase

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func parse(t *testing.T, doc string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte(doc), &obj.Object))
	return obj
}

const deployment = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels:
    openriti.dev/component: web
    app: web
  annotations:
    openriti.dev/dp-resource-hash: abc
spec:
  selector:
    matchLabels:
      openriti.dev/component: web
      openriti.dev/component-uid: uid-1
  template:
    metadata:
      labels:
        openriti.dev/component: web
        openriti.dev/component-uid: uid-1
      annotations:
        openriti.dev/dp-resource-hash: abc
    spec:
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms:
              - matchExpressions:
                  - key: openriti.dev/pool
                    operator: Exists
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
            - weight: 1
              podAffinityTerm:
                topologyKey: kubernetes.io/hostname
                labelSelector:
                  matchLabels:
                    openriti.dev/component: web
      containers:
        - name: main
          image: nginx
`

func TestTransformDeployment(t *testing.T) {
	t.Run("legacy renders openchoreo.dev keys only", func(t *testing.T) {
		obj := parse(t, deployment)
		Transform(obj, Legacy)
		assert.Equal(t, map[string]string{"openchoreo.dev/component": "web", "app": "web"}, obj.GetLabels())
		assert.Equal(t, map[string]string{"openchoreo.dev/dp-resource-hash": "abc"}, obj.GetAnnotations())
		sel, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "selector", "matchLabels")
		assert.Equal(t, map[string]string{"openchoreo.dev/component": "web", "openchoreo.dev/component-uid": "uid-1"}, sel)
		tpl, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
		assert.Equal(t, sel, tpl)
		anti, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "affinity",
			"podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution")
		term := anti[0].(map[string]any)["podAffinityTerm"].(map[string]any)
		assert.Equal(t, map[string]any{"openchoreo.dev/component": "web"},
			term["labelSelector"].(map[string]any)["matchLabels"])
		terms, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "affinity", "nodeAffinity",
			"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
		expr := terms[0].(map[string]any)["matchExpressions"].([]any)[0].(map[string]any)
		assert.Equal(t, "openriti.dev/pool", expr["key"], "node affinity matches node labels and is left alone")
	})

	t.Run("hybrid keeps old selectors and adds new labels", func(t *testing.T) {
		obj := parse(t, deployment)
		Transform(obj, Hybrid)
		sel, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "selector", "matchLabels")
		assert.Equal(t, map[string]string{"openchoreo.dev/component": "web", "openchoreo.dev/component-uid": "uid-1"}, sel)
		tpl, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
		assert.Equal(t, map[string]string{
			"openchoreo.dev/component": "web", "openchoreo.dev/component-uid": "uid-1",
			"openriti.dev/component": "web", "openriti.dev/component-uid": "uid-1",
		}, tpl)
		ann, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "annotations")
		assert.Equal(t, map[string]string{"openchoreo.dev/dp-resource-hash": "abc", "openriti.dev/dp-resource-hash": "abc"}, ann)
	})

	t.Run("new switches selectors and keeps both labels", func(t *testing.T) {
		hybrid := parse(t, deployment)
		Transform(hybrid, Hybrid)
		obj := parse(t, deployment)
		Transform(obj, New)
		sel, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "selector", "matchLabels")
		assert.Equal(t, map[string]string{"openriti.dev/component": "web", "openriti.dev/component-uid": "uid-1"}, sel)
		tplHybrid, _, _ := unstructured.NestedMap(hybrid.Object, "spec", "template", "metadata")
		tplNew, _, _ := unstructured.NestedMap(obj.Object, "spec", "template", "metadata")
		assert.Equal(t, tplHybrid, tplNew, "the pod template must not change between hybrid and new")
	})
}

func TestTransformLegacyInputIsCanonicalized(t *testing.T) {
	obj := parse(t, `
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: r
  labels:
    openriti.dev/component: web
    openchoreo.dev/endpoint-name: http
`)
	Transform(obj, New)
	assert.Equal(t, map[string]string{
		"openriti.dev/component": "web", "openriti.dev/endpoint-name": "http",
		"openchoreo.dev/component": "web", "openchoreo.dev/endpoint-name": "http",
	}, obj.GetLabels())
}

func TestTransformService(t *testing.T) {
	doc := `
apiVersion: v1
kind: Service
metadata:
  name: web
spec:
  selector:
    openriti.dev/component: web
`
	for phase, want := range map[Phase]string{Legacy: "openchoreo.dev/component", Hybrid: "openchoreo.dev/component", New: "openriti.dev/component"} {
		obj := parse(t, doc)
		Transform(obj, phase)
		sel, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "selector")
		assert.Equal(t, map[string]string{want: "web"}, sel, phase)
	}
}

func TestTransformStatefulSetVolumeClaimTemplates(t *testing.T) {
	obj := parse(t, `
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: db
spec:
  selector:
    matchLabels:
      openriti.dev/component: db
  template:
    metadata:
      labels:
        openriti.dev/component: db
  volumeClaimTemplates:
    - metadata:
        name: data
        labels:
          openriti.dev/component: db
`)
	Transform(obj, Hybrid)
	vcts, _, _ := unstructured.NestedSlice(obj.Object, "spec", "volumeClaimTemplates")
	vctLabels := vcts[0].(map[string]any)["metadata"].(map[string]any)["labels"]
	assert.Equal(t, map[string]any{"openchoreo.dev/component": "db"}, vctLabels, "immutable templates get no second key")
}

func TestTransformJobKeepsLegacyPodTemplate(t *testing.T) {
	doc := `
apiVersion: batch/v1
kind: Job
metadata:
  name: once
  labels:
    openriti.dev/component: once
spec:
  template:
    metadata:
      labels:
        openriti.dev/component: once
    spec:
      restartPolicy: Never
      containers:
        - name: main
          image: busybox
`
	for _, phase := range Phases {
		obj := parse(t, doc)
		Transform(obj, phase)
		tpl, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
		assert.Equal(t, map[string]string{"openchoreo.dev/component": "once"}, tpl, phase)
	}
}

func TestTransformNetworkPolicyPeers(t *testing.T) {
	doc := `
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: openchoreo-web
spec:
  podSelector:
    matchLabels:
      openriti.dev/component: web
  ingress:
    - from:
        - podSelector: {}
        - namespaceSelector:
            matchLabels:
              openriti.dev/namespace: default
              openriti.dev/environment: dev
        - namespaceSelector: {}
          podSelector:
            matchExpressions:
              - key: openriti.dev/system-component
                operator: Exists
`
	legacy := parse(t, doc)
	Transform(legacy, Legacy)
	peers, _, _ := unstructured.NestedSlice(legacy.Object, "spec", "ingress")
	assert.Len(t, peers[0].(map[string]any)["from"], 3, "legacy adds no peers")

	for _, phase := range []Phase{Hybrid, New} {
		obj := parse(t, doc)
		Transform(obj, phase)
		rules, _, _ := unstructured.NestedSlice(obj.Object, "spec", "ingress")
		from := rules[0].(map[string]any)["from"].([]any)
		require.Len(t, from, 5, phase)
		var keys []string
		for _, p := range from {
			nsSel, _ := p.(map[string]any)["namespaceSelector"].(map[string]any)
			if ns, ok := nsSel["matchLabels"].(map[string]any); ok {
				for k := range ns {
					keys = append(keys, k)
				}
			}
		}
		assert.ElementsMatch(t, []string{
			"openchoreo.dev/namespace", "openchoreo.dev/environment",
			"openriti.dev/namespace", "openriti.dev/environment",
		}, keys, phase)
	}
}

func TestTransformGroup(t *testing.T) {
	doc := `
apiVersion: openchoreo.dev/v1alpha1
kind: ObservabilityAlertRule
metadata:
  name: rule
  labels:
    openchoreo.dev/component-uid: uid-1
`
	for phase, want := range map[Phase]string{Legacy: "openchoreo.dev/v1alpha1", Hybrid: "openriti.dev/v1alpha1", New: "openriti.dev/v1alpha1"} {
		obj := parse(t, doc)
		Transform(obj, phase)
		assert.Equal(t, want, obj.GetAPIVersion(), phase)
	}
}

func TestLegacyFormIsPhaseIndependent(t *testing.T) {
	canonical := parse(t, deployment)
	legacy := parse(t, deployment)
	Transform(legacy, Legacy)
	assert.Equal(t, legacy.Object, LegacyForm(canonical.Object))
	assert.Equal(t, map[string]string{"openriti.dev/component": "web", "app": "web"}, canonical.GetLabels(),
		"LegacyForm leaves its input alone")
}

func TestOf(t *testing.T) {
	obj := &unstructured.Unstructured{}
	assert.Equal(t, New, Of(obj))
	obj.SetLabels(map[string]string{"openriti.dev/label-migration-phase": "hybrid"})
	assert.Equal(t, Hybrid, Of(obj))
	obj.SetLabels(map[string]string{"openriti.dev/label-migration-phase": "bogus"})
	assert.Equal(t, New, Of(obj))
	assert.True(t, Legacy.Before(Hybrid))
	assert.False(t, New.Before(Hybrid))
}
