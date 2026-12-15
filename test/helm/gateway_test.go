// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"bytes"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// renderedRoute is a route of the rendered chart, with the gateways it attaches to.
type renderedRoute struct {
	kind    string
	parents []map[string]any
}

// gatewayObjects returns the kinds of the Gateway API objects a render holds, and its routes.
func gatewayObjects(t *testing.T, rendered string) ([]string, []renderedRoute) {
	t.Helper()
	var kinds []string
	var routes []renderedRoute
	for _, doc := range strings.Split(rendered, "\n---") {
		obj := map[string]any{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("rendered document does not parse: %v", err)
		}
		kind, _ := obj["kind"].(string)
		switch kind {
		case "Gateway", "HTTPListenerPolicy":
			kinds = append(kinds, kind)
		case "HTTPRoute", "TLSRoute":
			spec, _ := obj["spec"].(map[string]any)
			refs, _ := spec["parentRefs"].([]any)
			route := renderedRoute{kind: kind}
			for _, ref := range refs {
				m, _ := ref.(map[string]any)
				route.parents = append(route.parents, m)
			}
			routes = append(routes, route)
		}
	}
	return kinds, routes
}

func gatewayArgs(extra ...string) []string {
	return append(slices.Clone(helmGuardOverrides), append([]string{
		"--set", "clusterGateway.tlsRoute.enabled=true",
		"--set", "clusterGateway.tlsRoute.hosts[0].host=cluster-gateway.example.com",
	}, extra...)...)
}

// TestChart_Gateway_RoutesAttachToTheChartsGateway pins the default: the chart creates
// gateway-default in its namespace, and its routes attach to it.
func TestChart_Gateway_RoutesAttachToTheChartsGateway(t *testing.T) {
	kinds, routes := gatewayObjects(t, renderControlPlane(t, gatewayArgs()...))

	if !slices.Contains(kinds, "Gateway") {
		t.Error("the chart does not create its Gateway")
	}
	if len(routes) != 2 {
		t.Fatalf("want the API's HTTPRoute and the cluster gateway's TLSRoute, got %d routes", len(routes))
	}
	for _, r := range routes {
		if len(r.parents) != 1 || r.parents[0]["name"] != "gateway-default" || r.parents[0]["namespace"] != "openriti-control-plane" {
			t.Errorf("%s attaches to %v, want gateway-default in openriti-control-plane", r.kind, r.parents)
		}
	}
}

// TestChart_Gateway_RoutesAttachToAnExistingGateway pins what openriti-migrate relocate
// relies on: with gateway.enabled false and gateway.parentRef set, the chart creates no
// Gateway, and its routes attach to the one an OpenChoreo release created.
func TestChart_Gateway_RoutesAttachToAnExistingGateway(t *testing.T) {
	kinds, routes := gatewayObjects(t, renderControlPlane(t, gatewayArgs(
		"--set", "gateway.enabled=false",
		"--set", "gateway.parentRef.namespace=openchoreo-control-plane",
	)...))

	if len(kinds) > 0 {
		t.Errorf("the chart creates %v, want no gateway of its own", kinds)
	}
	if len(routes) != 2 {
		t.Fatalf("want the API's HTTPRoute and the cluster gateway's TLSRoute, got %d routes", len(routes))
	}
	for _, r := range routes {
		if len(r.parents) != 1 || r.parents[0]["name"] != "gateway-default" || r.parents[0]["namespace"] != "openchoreo-control-plane" {
			t.Errorf("%s attaches to %v, want gateway-default in openchoreo-control-plane", r.kind, r.parents)
		}
		if r.kind == "TLSRoute" && r.parents[0]["sectionName"] != "tls-passthrough" {
			t.Errorf("TLSRoute attaches to %v, want the tls-passthrough listener", r.parents)
		}
	}
}

// TestChart_Gateway_NoGatewayNoRoutes pins that a chart with neither its own gateway nor
// a parentRef renders no routes, which would attach to a Gateway that does not exist.
func TestChart_Gateway_NoGatewayNoRoutes(t *testing.T) {
	_, routes := gatewayObjects(t, renderControlPlane(t, gatewayArgs("--set", "gateway.enabled=false")...))
	if len(routes) > 0 {
		t.Errorf("want no routes, got %d", len(routes))
	}
}

// renderObservabilityPlaneNetworkPolicy renders the observability plane chart's ingress
// NetworkPolicy with the given extra arguments.
func renderObservabilityPlaneNetworkPolicy(t *testing.T, extra ...string) map[string]any {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed; skipping the rendered chart check")
	}
	args := append([]string{
		"template", "openriti", observabilityPlaneChart,
		"--namespace", "openriti-observability-plane",
		"--kube-version", "1.31.0",
		"--show-only", "templates/networkpolicy.yaml",
		"--set", "observer.secretName=observer",
		"--set", "observer.controlPlaneApiUrl=http://api.example.com",
		"--set", "observer.extraEnvs[0].name=OBSERVER_BASE_URL",
		"--set", "observer.extraEnvs[0].value=http://observer.example.com",
	}, extra...)
	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), helm, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("failed to render %s: %v\n%s", observabilityPlaneChart, err, stderr.String())
	}
	for _, doc := range strings.Split(string(out), "\n---") {
		obj := map[string]any{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("rendered document does not parse: %v", err)
		}
		if md, _ := obj["metadata"].(map[string]any); md["name"] == "observability-plane-ingress" {
			return obj
		}
	}
	t.Fatal("the chart renders no observability-plane-ingress NetworkPolicy")
	return nil
}

// ingressPeers returns the peers of the policy's first ingress rule.
func ingressPeers(policy map[string]any) []any {
	spec, _ := policy["spec"].(map[string]any)
	rules, _ := spec["ingress"].([]any)
	rule, _ := rules[0].(map[string]any)
	peers, _ := rule["from"].([]any)
	return peers
}

// TestObservabilityPlane_NetworkPolicyAdmitsAnExistingGateway pins that the observability
// plane admits the proxies of a gateway in another namespace that its routes attach to, as
// during a migration, where the observer is otherwise unreachable through it.
func TestObservabilityPlane_NetworkPolicyAdmitsAnExistingGateway(t *testing.T) {
	if peers := ingressPeers(renderObservabilityPlaneNetworkPolicy(t)); len(peers) != 1 {
		t.Errorf("with its own gateway the policy admits only the namespace's pods, got %v", peers)
	}

	peers := ingressPeers(renderObservabilityPlaneNetworkPolicy(t,
		"--set", "gateway.enabled=false",
		"--set", "gateway.parentRef.namespace=openchoreo-observability-plane",
	))
	if len(peers) != 2 {
		t.Fatalf("want the namespace's pods and the gateway's proxies, got %v", peers)
	}
	gateway, _ := peers[1].(map[string]any)
	ns, _ := gateway["namespaceSelector"].(map[string]any)
	pods, _ := gateway["podSelector"].(map[string]any)
	nsLabels, _ := ns["matchLabels"].(map[string]any)
	podLabels, _ := pods["matchLabels"].(map[string]any)
	if nsLabels["kubernetes.io/metadata.name"] != "openchoreo-observability-plane" ||
		podLabels["gateway.networking.k8s.io/gateway-name"] != "gateway-default" {
		t.Errorf("want the proxies of gateway-default in openchoreo-observability-plane, got %v", gateway)
	}
}
