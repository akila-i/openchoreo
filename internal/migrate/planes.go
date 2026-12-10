// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller"
)

const targetPlaneObservability = "observabilityplane"

// PlaneKey names a plane for the --plane flag: KIND/NAME for a cluster-scoped plane and
// KIND/NAMESPACE/NAME for a namespaced one.
func PlaneKey(kind, namespace, name string) string {
	if namespace == "" {
		return kind + "/" + name
	}
	return kind + "/" + namespace + "/" + name
}

// releasePlane returns the key of the plane a RenderedRelease applies to.
func (m *Migrator) releasePlane(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease) (string, error) {
	env := &openchoreov1alpha1.Environment{}
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: rr.Namespace, Name: rr.Spec.EnvironmentName}, env); err != nil {
		return "", fmt.Errorf("environment %s/%s: %w", rr.Namespace, rr.Spec.EnvironmentName, err)
	}
	dp, err := controller.GetDataPlaneFromRef(ctx, m.cp, env.Namespace, env.Spec.DataPlaneRef)
	if err != nil {
		return "", fmt.Errorf("data plane of environment %s/%s: %w", env.Namespace, env.Name, err)
	}
	if rr.Spec.TargetPlane != targetPlaneObservability {
		if dp.DataPlane != nil {
			return PlaneKey("DataPlane", dp.DataPlane.Namespace, dp.DataPlane.Name), nil
		}
		return PlaneKey("ClusterDataPlane", "", dp.ClusterDataPlane.Name), nil
	}
	op, err := dp.GetObservabilityPlane(ctx, m.cp)
	if err != nil {
		return "", fmt.Errorf("observability plane of data plane %s: %w", dp.GetName(), err)
	}
	if op.ObservabilityPlane != nil {
		return PlaneKey("ObservabilityPlane", op.ObservabilityPlane.Namespace, op.ObservabilityPlane.Name), nil
	}
	return PlaneKey("ClusterObservabilityPlane", "", op.ClusterObservabilityPlane.Name), nil
}

// releaseClient returns the client of the plane a RenderedRelease applies to.
func (m *Migrator) releaseClient(ctx context.Context, rr *openchoreov1alpha1.RenderedRelease) (client.Client, string, error) {
	key, err := m.releasePlane(ctx, rr)
	if err != nil {
		return nil, "", err
	}
	c, err := m.planeClient(key)
	return c, key, err
}
