// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"regexp"
	"sort"
	"strings"
)

// DefaultNamespaces maps the OpenChoreo plane namespaces to the OpenRiti ones. The workflow
// plane is not relocated yet.
var DefaultNamespaces = map[string]string{
	"openchoreo-control-plane":       "openriti-control-plane",
	"openchoreo-data-plane":          "openriti-data-plane",
	"openchoreo-observability-plane": "openriti-observability-plane",
}

// renamer rewrites the strings of Helm values for the relocated namespaces.
type renamer struct {
	namespaces []*regexp.Regexp
	targets    []string
	plane      bool
}

var (
	apiHostPattern   = regexp.MustCompile(`(^|[^a-z0-9-])openchoreo-api(\.|:[0-9])`)
	planeNamePattern = regexp.MustCompile(`(^|[^a-z0-9-])openchoreo-(controller-manager|rca-agent|finops-agent|remote-agent-router|cluster-gateway-ca|cluster-gateway-internal-ca|backstage)($|[^a-z0-9-])`)
	imagePrefixes    = []struct{ old, new string }{
		{"cr.openchoreo.dev/openchoreo/openchoreo-api", "ghcr.io/openriti/openriti-api"},
		{"ghcr.io/openchoreo/openchoreo-api", "ghcr.io/openriti/openriti-api"},
		{"openchoreo-ui", "openriti-ui"},
		{"cr.openchoreo.dev/openchoreo/", "ghcr.io/openriti/"},
		{"ghcr.io/openchoreo/", "ghcr.io/openriti/"},
	}
)

// newRenamer returns a renamer for the namespaces in moves. A plane renamer also renames the
// values keys, images and object names the OpenRiti plane charts renamed.
func newRenamer(moves map[string]string, plane bool) *renamer {
	r := &renamer{plane: plane}
	olds := make([]string, 0, len(moves))
	for old := range moves {
		olds = append(olds, old)
	}
	sort.Slice(olds, func(i, j int) bool { return len(olds[i]) > len(olds[j]) })
	for _, old := range olds {
		r.namespaces = append(r.namespaces, regexp.MustCompile(`(^|[^a-z0-9-])`+regexp.QuoteMeta(old)+`($|[^a-z0-9-])`))
		r.targets = append(r.targets, moves[old])
	}
	return r
}

func (r *renamer) str(s string) string {
	for i, re := range r.namespaces {
		s = replaceAllOverlapping(re, s, "${1}"+r.targets[i]+"${2}")
	}
	s = apiHostPattern.ReplaceAllString(s, "${1}openriti-api${2}")
	if !r.plane {
		return s
	}
	for _, p := range imagePrefixes {
		s = strings.ReplaceAll(s, p.old, p.new)
	}
	return replaceAllOverlapping(planeNamePattern, s, "${1}openriti-${2}${3}")
}

// replaceAllOverlapping repeats a replacement whose matches share a boundary character, such
// as two namespaces separated by one comma.
func replaceAllOverlapping(re *regexp.Regexp, s, repl string) string {
	for {
		next := re.ReplaceAllString(s, repl)
		if next == s {
			return s
		}
		s = next
	}
}

func (r *renamer) key(k string) string {
	if !r.plane {
		return k
	}
	return strings.ReplaceAll(k, "openchoreoApi", "openritiApi")
}

// value returns a copy of v with its strings, and for a plane renamer its keys, renamed.
func (r *renamer) value(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if r.plane && k == "fullnameOverride" && val == "openchoreo" {
				out[k] = "openriti"
				continue
			}
			out[r.key(k)] = r.value(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = r.value(val)
		}
		return out
	case string:
		return r.str(t)
	default:
		return v
	}
}

// moduleValues returns the values to install a module release with in its new namespace: the
// values its operator set, and every chart default that names a relocated namespace. Lists are
// set whole, since Helm replaces a list rather than merging it.
func (r *renamer) moduleValues(user, all map[string]any) map[string]any {
	out, _ := r.value(user).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	r.overlay(out, nil, all)
	return out
}

func (r *renamer) overlay(out map[string]any, path []string, v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			r.overlay(out, append(append([]string{}, path...), k), val)
		}
	case []any, string:
		renamed := r.value(t)
		if !equalValues(renamed, t) {
			setPath(out, path, renamed)
		}
	}
}

func setPath(m map[string]any, path []string, v any) {
	for i, k := range path {
		if i == len(path)-1 {
			m[k] = v
			return
		}
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
}

func equalValues(a, b any) bool {
	switch at := a.(type) {
	case []any:
		bt, ok := b.([]any)
		if !ok || len(at) != len(bt) {
			return false
		}
		for i := range at {
			if !equalValues(at[i], bt[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bt, ok := b.(map[string]any)
		if !ok || len(at) != len(bt) {
			return false
		}
		for k, v := range at {
			if !equalValues(v, bt[k]) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}
