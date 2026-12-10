// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"log"
)

func main() {
	var (
		configDir = flag.String("config-dir", "./config", "Path to the kubebuilder config directory")
		chartDir  = flag.String(
			"chart-dir",
			"./install/helm/openriti-control-plane",
			"Path to the helm chart directory",
		)
		controllerSubDir = flag.String(
			"controller-subdir",
			"controller-manager",
			"Subdirectory within templates for controller resources",
		)
		crdDir   = flag.String("crd-dir", "", "Directory to copy the CRDs to; empty skips them")
		crdKeep  = flag.Bool("crd-keep", false, "Annotate the CRDs with helm.sh/resource-policy: keep")
		crdsOnly = flag.Bool("crds-only", false, "Copy the CRDs only, without RBAC and webhooks")
	)
	flag.Parse()

	generator := NewGenerator(*configDir, *chartDir, *controllerSubDir)
	generator.crdDir = *crdDir
	generator.crdKeep = *crdKeep
	generator.crdsOnly = *crdsOnly

	if err := generator.Run(); err != nil {
		log.Fatalf("Failed to generate helm chart: %v", err)
	}

	fmt.Println("Helm chart generated successfully")
}
