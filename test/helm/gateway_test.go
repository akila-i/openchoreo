// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package helm

import (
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
