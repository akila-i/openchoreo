// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Scope selects the bindings a command acts on. The zero Scope selects every binding.
type Scope struct {
	// Namespace is a control plane namespace.
	Namespace string
	// Project, Environment and Component match the bindings' owner and environment. Only
	// ReleaseBindings have a component.
	Project     string
	Environment string
	Component   string
}

// IsZero reports whether the scope selects every binding.
func (s Scope) IsZero() bool {
	return s == Scope{}
}

func (s Scope) String() string {
	if s.IsZero() {
		return "every binding"
	}
	var parts []string
	for _, p := range []struct{ name, value string }{
		{"namespace", s.Namespace}, {"project", s.Project}, {"environment", s.Environment}, {"component", s.Component},
	} {
		if p.value != "" {
			parts = append(parts, p.name+" "+p.value)
		}
	}
	return strings.Join(parts, ", ")
}

// matches reports whether the scope selects a binding of the given kind.
func (s Scope) matches(kind string, obj *unstructured.Unstructured) bool {
	if s.Component != "" && kind != "ReleaseBinding" {
		return false
	}
	if s.Namespace != "" && obj.GetNamespace() != s.Namespace {
		return false
	}
	project, _, _ := unstructured.NestedString(obj.Object, "spec", "owner", "projectName")
	environment, _, _ := unstructured.NestedString(obj.Object, "spec", "environment")
	component, _, _ := unstructured.NestedString(obj.Object, "spec", "owner", "componentName")
	return (s.Project == "" || project == s.Project) &&
		(s.Environment == "" || environment == s.Environment) &&
		(s.Component == "" || component == s.Component)
}
