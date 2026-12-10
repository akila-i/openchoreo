// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

// copyCRDs copies CRD manifests from config/crd/bases to the CRD directory
func (g *Generator) copyCRDs() error {
	log.Println("Copying CRDs...")

	srcDir := filepath.Join(g.configDir, "crd", "bases")
	dstDir := g.crdDir

	// Ensure destination directory exists
	if err := ensureDir(dstDir); err != nil {
		return fmt.Errorf("failed to create CRD directory: %w", err)
	}

	// Read all CRD files from source directory
	crdFiles, err := filepath.Glob(filepath.Join(srcDir, "*.yaml"))
	if err != nil {
		return fmt.Errorf("failed to list CRD files: %w", err)
	}

	log.Printf("Found %d CRD files to copy", len(crdFiles))

	// Copy each CRD file
	for _, srcFile := range crdFiles {
		// Get just the filename
		filename := filepath.Base(srcFile)
		dstFile := filepath.Join(dstDir, filename)

		if err := g.copyCRDFile(srcFile, dstFile); err != nil {
			return fmt.Errorf("failed to copy CRD %s: %w", filename, err)
		}

		log.Printf("  Copied: %s -> %s", srcFile, dstFile)
	}

	return nil
}

// copyCRDFile copies a CRD file and removes the leading --- if present
func (g *Generator) copyCRDFile(src, dst string) error {
	content, err := os.ReadFile(src)
	if err != nil {
		return err
	}

	// Remove leading --- if present
	content = bytes.TrimPrefix(content, []byte("---\n"))

	if g.crdKeep {
		content, err = keepOnUninstall(content)
		if err != nil {
			return err
		}
	}

	return os.WriteFile(dst, content, 0644) //nolint:gosec // Generated Helm chart files need to be readable
}

// keepOnUninstall annotates a CRD so that helm uninstall leaves it, and the resources it serves, in place.
func keepOnUninstall(content []byte) ([]byte, error) {
	const keep = "    helm.sh/resource-policy: keep\n"
	switch {
	case bytes.Contains(content, []byte("\nmetadata:\n  annotations:\n")):
		return bytes.Replace(content, []byte("\nmetadata:\n  annotations:\n"),
			[]byte("\nmetadata:\n  annotations:\n"+keep), 1), nil
	case bytes.Contains(content, []byte("\nmetadata:\n")):
		return bytes.Replace(content, []byte("\nmetadata:\n"),
			[]byte("\nmetadata:\n  annotations:\n"+keep), 1), nil
	default:
		return nil, fmt.Errorf("no metadata block")
	}
}
