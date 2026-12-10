// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package fsmode

import (
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/openchoreo/openchoreo/pkg/fsindex/index"
)

// OpenChoreo resource GroupVersionKinds
var (
	ComponentGVK            = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "Component"}
	ComponentTypeGVK        = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "ComponentType"}
	WorkloadGVK             = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "Workload"}
	TraitGVK                = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "Trait"}
	ComponentReleaseGVK     = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "ComponentRelease"}
	ReleaseBindingGVK       = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "ReleaseBinding"}
	ReleaseLineGVK          = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "ReleaseLine"}
	DeploymentPipelineGVK   = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "DeploymentPipeline"}
	ProjectGVK              = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "Project"}
	EnvironmentGVK          = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "Environment"}
	DataPlaneGVK            = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "DataPlane"}
	ClusterComponentTypeGVK = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "ClusterComponentType"}
	ClusterTraitGVK         = schema.GroupVersionKind{Group: "openriti.dev", Version: "v1alpha1", Kind: "ClusterTrait"}
)

// WarnLegacyInput prints a warning for each resource of the repository that was written for
// OpenChoreo and translated to OpenRiti when it was indexed.
func WarnLegacyInput(idx *index.Index) {
	for _, w := range idx.Warnings() {
		fmt.Fprintf(os.Stderr, "Warning: %s (OpenChoreo input translated to OpenRiti)\n", w)
	}
}
