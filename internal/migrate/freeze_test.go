// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

func TestOnlyLegacyGroup(t *testing.T) {
	rule := func(groups ...string) admissionregistrationv1.RuleWithOperations {
		return admissionregistrationv1.RuleWithOperations{Rule: admissionregistrationv1.Rule{APIGroups: groups}}
	}
	assert.True(t, onlyLegacyGroup([]admissionregistrationv1.RuleWithOperations{rule("openchoreo.dev"), rule("openchoreo.dev")}))
	assert.False(t, onlyLegacyGroup(nil))
	assert.False(t, onlyLegacyGroup([]admissionregistrationv1.RuleWithOperations{rule("openchoreo.dev"), rule("openriti.dev")}))
	assert.False(t, onlyLegacyGroup([]admissionregistrationv1.RuleWithOperations{rule("openchoreo.dev", "*")}))
	assert.False(t, onlyLegacyGroup([]admissionregistrationv1.RuleWithOperations{rule()}))
	assert.False(t, onlyLegacyGroup([]admissionregistrationv1.RuleWithOperations{rule("monitoring.coreos.com")}))
}
