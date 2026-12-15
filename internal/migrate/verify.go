// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openchoreo/openchoreo/internal/labelphase"
	"github.com/openchoreo/openchoreo/internal/labels"
)

// Preflight reports what a migration would copy, and fails on what would stop it: missing
// openriti.dev CRDs and objects that are being deleted.
func (m *Migrator) Preflight(ctx context.Context) error {
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}
	var deleting []string
	total := 0
	for _, kind := range kinds {
		items, err := m.listLegacy(ctx, kind)
		if err != nil {
			return err
		}
		total += len(items)
		m.printf("%-40s %d", kind.Kind, len(items))
		for i := range items {
			if items[i].GetDeletionTimestamp() != nil {
				deleting = append(deleting, kind.Kind+" "+objectKey(&items[i]))
			}
		}
	}
	m.printf("%d openchoreo.dev objects to copy", total)
	frozen, err := m.frozen(ctx)
	if err != nil {
		return err
	}
	m.printf("control plane frozen: %t", frozen)
	if len(deleting) > 0 {
		return fmt.Errorf("objects are being deleted; let OpenChoreo finish deleting them first: %s", strings.Join(deleting, ", "))
	}
	return nil
}

// VerifyOptions tunes Verify.
type VerifyOptions struct {
	// Scope selects the bindings whose releases are checked. The copies are always checked.
	Scope Scope
}

// Verify checks that every openchoreo.dev object has its openriti.dev copy, and reports the
// label migration phase of the selected bindings and how their releases settled.
func (m *Migrator) Verify(ctx context.Context, opts VerifyOptions) error {
	kinds, err := m.legacyKinds(ctx)
	if err != nil {
		return err
	}
	var problems []string
	for _, kind := range kinds {
		items, err := m.listLegacy(ctx, kind)
		if err != nil {
			return err
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind.newGVK().GroupVersion().WithKind(kind.Kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			return fmt.Errorf("list %s: %w", kind.Plural, err)
		}
		copies := map[string]string{}
		for i := range list.Items {
			copies[objectKey(&list.Items[i])] = list.Items[i].GetAnnotations()[labels.AnnotationKeyLegacyUID]
		}
		for i := range items {
			key := objectKey(&items[i])
			legacyUID, ok := copies[key]
			switch {
			case !ok:
				problems = append(problems, kind.Kind+" "+key+" has no copy")
			case legacyUID != string(items[i].GetUID()):
				problems = append(problems, kind.Kind+" "+key+" has a copy of another object")
			}
		}
		m.printf("%-40s %d old, %d new", kind.Kind, len(items), len(list.Items))
	}

	bindings, err := m.selectBindings(ctx, opts.Scope)
	if err != nil {
		return err
	}
	if on, err := m.installLegacyKeys(ctx); err == nil {
		labels.SetLegacyKeys(on)
	}
	counts := map[labelphase.Phase]int{}
	held := 0
	for _, b := range bindings {
		phase := labelphase.Of(b.obj)
		counts[phase]++
		releases, err := m.releasesOf(ctx, b)
		if err != nil {
			return err
		}
		for _, rr := range releases {
			if holder := heldBy(rr); holder != "" {
				held++
				problems = append(problems, fmt.Sprintf("%s: RenderedRelease %s is held by %s", b, objectKey(rr), holder))
				continue
			}
			settled, reason, err := m.releaseSettled(ctx, rr)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: RenderedRelease %s: %v", b, objectKey(rr), err))
				continue
			}
			if !settled {
				problems = append(problems, fmt.Sprintf("%s: RenderedRelease %s: %s", b, objectKey(rr), reason))
			}
		}
	}
	m.printf("bindings by phase (%s): legacy %d, hybrid %d, new %d, native %d", opts.Scope,
		counts[labelphase.Legacy], counts[labelphase.Hybrid], counts[labelphase.New], counts[labelphase.Native])
	if held > 0 {
		m.printf("%d releases are held; run the command that holds them again to finish it", held)
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d problems:\n  %s", len(problems), strings.Join(problems, "\n  "))
	}
	m.printf("verified")
	return nil
}
