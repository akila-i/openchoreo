// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller/renderedrelease"
)

// The commands that hold releases. A hold names its command, so that one command does not
// lift another's hold.
const (
	holderPromote  = "openriti-migrate promote"
	holderGateways = "openriti-migrate gateways"
)

// heldBy returns the command that holds a release, or "".
func heldBy(rr *openchoreov1alpha1.RenderedRelease) string {
	return rr.Annotations[renderedrelease.HoldAnnotation]
}

// hold stops the RenderedRelease controller from applying a release, until release lifts it.
// The binding keeps rendering the release.
func (m *Migrator) hold(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, holder string) error {
	switch heldBy(rr) {
	case holder:
		return nil
	case "":
	default:
		return fmt.Errorf("RenderedRelease %s is held by %s", objectKey(rr), heldBy(rr))
	}
	if err := m.patchHold(ctx, rr, holder); err != nil {
		return fmt.Errorf("hold RenderedRelease %s: %w", objectKey(rr), err)
	}
	return nil
}

// release lifts a command's hold on a release, so that its controller applies it again.
func (m *Migrator) release(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, holder string) error {
	if heldBy(rr) != holder {
		return nil
	}
	if err := m.patchHold(ctx, rr, ""); err != nil {
		return fmt.Errorf("lift the hold on RenderedRelease %s: %w", objectKey(rr), err)
	}
	return nil
}

// patchHold sets the hold annotation to holder, or removes it when holder is "". A release
// deleted meanwhile needs no hold.
func (m *Migrator) patchHold(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease, holder string) error {
	var value any
	if holder != "" {
		value = holder
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{renderedrelease.HoldAnnotation: value},
	}})
	if err != nil {
		return err
	}
	if err := m.cp.Patch(ctx, rr, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
		return client.IgnoreNotFound(err)
	}
	if rr.Annotations == nil {
		rr.Annotations = map[string]string{}
	}
	if holder == "" {
		delete(rr.Annotations, renderedrelease.HoldAnnotation)
	} else {
		rr.Annotations[renderedrelease.HoldAnnotation] = holder
	}
	return nil
}
