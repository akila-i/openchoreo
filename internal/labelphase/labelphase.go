// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package labelphase rewrites the objects a RenderedRelease applies to a plane for the label
// migration phase of its binding, so that objects OpenChoreo created move from openchoreo.dev
// keys to openriti.dev keys without breaking immutable selectors.
//
//   - legacy: everything is rendered with openchoreo.dev keys and the openchoreo.dev group, as
//     OpenChoreo rendered it, so nothing on the plane changes.
//   - hybrid: selectors keep the openchoreo.dev keys; labels and annotations carry both keys, so
//     every pod rolls once and ends up with both. Network policy peers match either key.
//   - new: selectors use the openriti.dev keys; labels and annotations still carry both. Objects
//     with an immutable selector must be recreated with the orphan propagation policy.
//
// A binding without the phase label is in the new phase.
package labelphase

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// Phase is a label migration phase.
type Phase string

const (
	Legacy Phase = "legacy"
	Hybrid Phase = "hybrid"
	New    Phase = "new"
)

// Phases lists the phases in the order a binding moves through them.
var Phases = []Phase{Legacy, Hybrid, New}

const (
	fieldMatchLabels      = "matchLabels"
	fieldMatchExpressions = "matchExpressions"
)

// Parse returns the phase a label value names.
func Parse(s string) (Phase, error) {
	switch p := Phase(s); p {
	case Legacy, Hybrid, New:
		return p, nil
	}
	return "", fmt.Errorf("unknown label migration phase %q: must be one of legacy, hybrid, new", s)
}

// Of returns the phase the label of an object names: New when it has none, or one that is not
// a phase.
func Of(obj metav1.Object) Phase {
	p, err := Parse(obj.GetLabels()[labels.LabelKeyLabelMigrationPhase])
	if err != nil {
		return New
	}
	return p
}

// Before reports whether p comes before other.
func (p Phase) Before(other Phase) bool {
	return p.rank() < other.rank()
}

func (p Phase) rank() int {
	for i, phase := range Phases {
		if phase == p {
			return i
		}
	}
	return len(Phases)
}

// selectorPrefix is the key prefix selectors use in the phase.
func (p Phase) selectorPrefix() string {
	if p == New {
		return labels.KeyPrefix
	}
	return labels.LegacyKeyPrefix
}

// extraPrefix is the prefix of the second key that labels, annotations and network policy peers
// carry in the phase, or "" when there is none.
func (p Phase) extraPrefix() string {
	switch p {
	case Hybrid:
		return labels.KeyPrefix
	case New:
		return labels.LegacyKeyPrefix
	}
	return ""
}

// group is the API group objects of OpenRiti kinds are applied in.
func (p Phase) group() string {
	if p == Legacy {
		return openchoreov1alpha1.LegacyGroupVersion.Group
	}
	return openchoreov1alpha1.GroupVersion.Group
}

// Transform rewrites a rendered object, in place, for the phase.
func Transform(obj *unstructured.Unstructured, phase Phase) {
	transform(obj.Object, phase)
}

// LegacyForm returns a copy of a rendered object with every key and the group of OpenRiti kinds
// in their openchoreo.dev form, the way OpenChoreo rendered it. The rollout hashes are computed
// over it, so that they don't change when a binding moves to another phase.
func LegacyForm(obj map[string]any) map[string]any {
	out, _ := deepCopy(obj).(map[string]any)
	transform(out, Legacy)
	return out
}

func transform(obj map[string]any, phase Phase) {
	kind, _ := obj["kind"].(string)
	setGroup(obj, phase.group())

	w := walker{prefix: phase.selectorPrefix(), extra: phase.extraPrefix(), kind: kind}
	w.object(obj)

	if w.extra != "" {
		addPeerTwins(obj, kind, w.prefix, w.extra)
	}
}

func setGroup(obj map[string]any, group string) {
	apiVersion, _ := obj["apiVersion"].(string)
	g, version, found := strings.Cut(apiVersion, "/")
	if !found {
		return
	}
	if g == openchoreov1alpha1.GroupVersion.Group || g == openchoreov1alpha1.LegacyGroupVersion.Group {
		obj["apiVersion"] = group + "/" + version
	}
}

// walker renames the keys of the label sites of an object to one prefix and, with extra set,
// adds a second key with the other prefix to the labels and annotations.
type walker struct {
	prefix string
	extra  string
	kind   string
}

func (w walker) object(obj map[string]any) {
	w.metadata(obj["metadata"], true)
	spec, ok := obj["spec"].(map[string]any)
	if !ok {
		return
	}
	switch w.kind {
	case "Service":
		if selector, ok := spec["selector"].(map[string]any); ok {
			spec["selector"] = renameMap(selector, w.prefix)
		}
	case "Job":
		// A Job's pod template is immutable, so it keeps the keys OpenChoreo created it with.
		if template, ok := spec["template"].(map[string]any); ok {
			legacy := walker{prefix: labels.LegacyKeyPrefix, kind: w.kind}
			legacy.metadata(template["metadata"], false)
			legacy.walk(template["spec"], false, true)
		}
		for k, child := range spec {
			if k != "template" {
				w.walk(map[string]any{k: child}, false, false)
			}
		}
		return
	}
	w.walk(spec, false, false)
}

// metadata rewrites the labels and annotations of an object or of a template in it. Mutable
// ones also get the second key.
func (w walker) metadata(v any, mutable bool) {
	meta, ok := v.(map[string]any)
	if !ok {
		return
	}
	for _, field := range []string{"labels", "annotations"} {
		m, ok := meta[field].(map[string]any)
		if !ok {
			continue
		}
		m = renameMap(m, w.prefix)
		if mutable && w.extra != "" {
			addTwins(m, w.prefix, w.extra)
		}
		meta[field] = m
	}
}

// walk visits the nested fields of a spec. nodeAffinity's terms match node labels, which are
// not OpenRiti's, so they are left alone.
func (w walker) walk(v any, inNodeAffinity, immutable bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			switch k {
			case "metadata":
				w.metadata(child, !immutable)
			case "volumeClaimTemplates":
				w.walkImmutable(child, inNodeAffinity)
				continue
			case fieldMatchLabels:
				if m, ok := child.(map[string]any); ok && !inNodeAffinity {
					t[k] = renameMap(m, w.prefix)
				}
				continue
			case fieldMatchExpressions:
				if !inNodeAffinity {
					renameExpressionKeys(child, w.prefix)
				}
				continue
			case "nodeAffinity":
				w.walk(child, true, immutable)
				continue
			}
			w.walk(child, inNodeAffinity, immutable)
		}
	case []any:
		for _, item := range t {
			w.walk(item, inNodeAffinity, immutable)
		}
	}
}

// walkImmutable visits templates the plane never updates, such as volumeClaimTemplates: their
// keys follow the selector prefix and get no second key.
func (w walker) walkImmutable(v any, inNodeAffinity bool) {
	items, ok := v.([]any)
	if !ok {
		return
	}
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			w.metadata(m["metadata"], false)
			w.walk(m["spec"], inNodeAffinity, true)
		}
	}
}

// renameMap returns m with every OpenRiti key under prefix. A value already under prefix wins.
func renameMap(m map[string]any, prefix string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		renamed := withPrefix(k, prefix)
		if renamed != k {
			if _, ok := m[renamed]; ok {
				continue
			}
		}
		out[renamed] = v
	}
	return out
}

// addTwins adds, for every key under prefix, the same key under extra.
func addTwins(m map[string]any, prefix, extra string) {
	for k, v := range m {
		if rest, ok := strings.CutPrefix(k, prefix); ok {
			if _, exists := m[extra+rest]; !exists {
				m[extra+rest] = v
			}
		}
	}
}

func renameExpressionKeys(v any, prefix string) {
	items, ok := v.([]any)
	if !ok {
		return
	}
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			if key, ok := m["key"].(string); ok {
				m["key"] = withPrefix(key, prefix)
			}
		}
	}
}

// withPrefix returns key under prefix when it is an OpenRiti or OpenChoreo key.
func withPrefix(key, prefix string) string {
	for _, p := range []string{labels.KeyPrefix, labels.LegacyKeyPrefix} {
		if rest, ok := strings.CutPrefix(key, p); ok {
			return prefix + rest
		}
	}
	return key
}

// addPeerTwins adds, to the peers of a network policy that select on OpenRiti keys, a copy that
// selects on the other prefix. Peers are ORed, so the policy admits pods and namespaces that
// carry either key.
func addPeerTwins(obj map[string]any, kind, prefix, extra string) {
	spec, _ := obj["spec"].(map[string]any)
	switch kind {
	case "NetworkPolicy":
		twinRulePeers(spec, "ingress", "from", prefix, extra)
		twinRulePeers(spec, "egress", "to", prefix, extra)
	case "CiliumNetworkPolicy", "CiliumClusterwideNetworkPolicy":
		specs := []any{spec}
		if more, ok := obj["specs"].([]any); ok {
			specs = append(specs, more...)
		}
		for _, s := range specs {
			m, _ := s.(map[string]any)
			twinRulePeers(m, "ingress", "fromEndpoints", prefix, extra)
			twinRulePeers(m, "egress", "toEndpoints", prefix, extra)
		}
	}
}

func twinRulePeers(spec map[string]any, rulesField, peersField, prefix, extra string) {
	if spec == nil {
		return
	}
	rules, _ := spec[rulesField].([]any)
	for _, r := range rules {
		rule, ok := r.(map[string]any)
		if !ok {
			continue
		}
		peers, ok := rule[peersField].([]any)
		if !ok {
			continue
		}
		var twins []any
		for _, p := range peers {
			peer, ok := p.(map[string]any)
			if !ok || !selectsOn(peer, prefix) {
				continue
			}
			twin, _ := deepCopy(peer).(map[string]any)
			renameSelectors(twin, extra)
			twins = append(twins, twin)
		}
		rule[peersField] = append(peers, twins...)
	}
}

// selectsOn reports whether a peer or selector uses a key under prefix.
func selectsOn(v any, prefix string) bool {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			switch k {
			case fieldMatchLabels:
				if m, ok := child.(map[string]any); ok {
					for key := range m {
						if strings.HasPrefix(key, prefix) {
							return true
						}
					}
				}
			case fieldMatchExpressions:
				items, _ := child.([]any)
				for _, item := range items {
					if m, ok := item.(map[string]any); ok {
						if key, _ := m["key"].(string); strings.HasPrefix(key, prefix) {
							return true
						}
					}
				}
			default:
				if selectsOn(child, prefix) {
					return true
				}
			}
		}
	case []any:
		for _, item := range t {
			if selectsOn(item, prefix) {
				return true
			}
		}
	}
	return false
}

func renameSelectors(v any, prefix string) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			switch k {
			case fieldMatchLabels:
				if m, ok := child.(map[string]any); ok {
					t[k] = renameMap(m, prefix)
				}
			case fieldMatchExpressions:
				renameExpressionKeys(child, prefix)
			default:
				renameSelectors(child, prefix)
			}
		}
	case []any:
		for _, item := range t {
			renameSelectors(item, prefix)
		}
	}
}

// deepCopy copies the maps and slices of a rendered value. Rendered values may hold numbers of
// any Go type, which runtime.DeepCopyJSON refuses.
func deepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, child := range t {
			out[k] = deepCopy(child)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, child := range t {
			out[i] = deepCopy(child)
		}
		return out
	}
	return v
}

// Propagate copies the phase label of a binding to the labels of the RenderedRelease it
// produces, which applies the phase.
func Propagate(binding metav1.Object, releaseLabels map[string]string) {
	if v, ok := binding.GetLabels()[labels.LabelKeyLabelMigrationPhase]; ok {
		releaseLabels[labels.LabelKeyLabelMigrationPhase] = v
	}
}
