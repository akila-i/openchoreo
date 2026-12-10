# This makefile contains all the make targets related to Helm charts.

HELM_CHARTS_DIR := $(PROJECT_DIR)/install/helm
HELM_CHARTS := $(wildcard $(HELM_CHARTS_DIR)/*)
HELM_CHART_NAMES := $(foreach c,$(HELM_CHARTS),$(notdir $(c)))
HELM_CHART_VERSION ?= 0.0.0-latest-dev

HELM_CHARTS_OUTPUT_DIR := $(PROJECT_BIN_DIR)/dist/charts
HELM_OCI_REGISTRY ?= oci://ghcr.io/openriti/helm-charts
# Community modules (observability, FinOps) are published by OpenChoreo.
MODULES_HELM_OCI_REGISTRY ?= oci://ghcr.io/openchoreo/helm-charts

# Define the controller image that is used in the Choreo helm chart.
# This value should be equal to the controller image define in `DOCKER_BUILD_IMAGES` in docker.mk
HELM_CONTROLLER_IMAGE := $(IMAGE_REPO_PREFIX)/controller
HELM_CONTROLLER_IMAGE_PULL_POLICY ?= Always

# CRDs an observability plane serves, installed by openriti-crds when observabilityPlane.enabled
OBSERVABILITY_PLANE_CRDS := \
	observabilityalertrules

##@ Helm

# Define the generation targets for the helm charts that are required for the helm package and push.
# Ex: make helm-generate.cilium, make helm-generate.choreo
.PHONY: helm-generate.%
helm-generate.%: yq helm-schema ## Generate helm chart for the specified chart name.
	@if [ -z "$(filter $*,$(HELM_CHART_NAMES))" ]; then \
    		$(call log_error, Invalid helm generate target '$*'); \
    		exit 1; \
	fi
	$(eval CHART_NAME := $(word 1,$(subst ., ,$*)))
	$(eval CHART_PATH := $(HELM_CHARTS_DIR)/$(CHART_NAME))
	@$(call log_info, Generating helm chart '$(CHART_NAME)')
	@case ${CHART_NAME} in \
	"openriti-crds") \
		$(call log_info, Generating CRDs for the crds chart); \
		$(MAKE) manifests; \
		rm -f $(CHART_PATH)/files/*/*.yaml; \
		$(KUBEBUILDER_HELM_GEN) -config-dir $(PROJECT_DIR)/config -chart-dir $(CHART_PATH) -crds-only -crd-keep -crd-dir $(CHART_PATH)/files/control-plane || exit 1; \
		mkdir -p $(CHART_PATH)/files/observability-plane; \
		for crd in $(OBSERVABILITY_PLANE_CRDS); do \
			$(call log_info, Moving $$crd CRD to the observability plane CRDs); \
			mv $(CHART_PATH)/files/control-plane/openriti.dev_$$crd.yaml $(CHART_PATH)/files/observability-plane/ || exit 1; \
		done; \
		;; \
	"openriti-control-plane") \
		$(call log_info, Generating resources for control-plane chart); \
		$(MAKE) manifests; \
		$(call log_info, Running helm-gen for openriti-control-plane chart); \
		$(KUBEBUILDER_HELM_GEN) -config-dir $(PROJECT_DIR)/config -chart-dir $(CHART_PATH) -controller-subdir controller-manager; \
		$(call log_info, Removing ObservabilityPlane related RBAC from control-plane chart); \
		for crd in $(OBSERVABILITY_PLANE_CRDS); do \
			$(call log_info, Removing $$crd RBAC from control-plane chart); \
			sed -i.bak "/$$crd/d" $(CHART_PATH)/templates/controller-manager/controller-manager-role.yaml && \
			rm -f $(CHART_PATH)/templates/controller-manager/controller-manager-role.yaml.bak; \
		done; \
		$(call log_info, Generating built-in resource tree rules for control-plane chart); \
		go run $(PROJECT_DIR)/hack/resource-tree-builtin-rules -output $(CHART_PATH)/files/resource-tree-builtin-rules.yaml || exit 1; \
		;; \
	esac
	helm dependency update $(CHART_PATH)
	@$(call log_info, Generating values.schema.json for '$(CHART_NAME)')
	$(HELM_SCHEMA) -c $(CHART_PATH) --no-dependencies -a
	helm lint $(CHART_PATH)



.PHONY: helm-generate
helm-generate: $(addprefix helm-generate., $(HELM_CHART_NAMES)) ## Generate all helm charts.


.PHONY: helm-package.%
helm-package.%: helm-generate.% ## Package helm chart for the specified chart name.
	@if [ -z "$(filter $*,$(HELM_CHART_NAMES))" ]; then \
    		$(call log_error, Invalid helm package target '$*'); \
    		exit 1; \
	fi
	$(eval CHART_NAME := $(word 1,$(subst ., ,$*)))
	$(eval CHART_PATH := $(HELM_CHARTS_DIR)/$(CHART_NAME))
	helm package $(CHART_PATH) --app-version ${TAG} --version ${HELM_CHART_VERSION} --destination $(HELM_CHARTS_OUTPUT_DIR)

.PHONY: helm-package
helm-package: $(addprefix helm-package., $(HELM_CHART_NAMES)) ## Package all helm charts.

.PHONY: helm-push.%
helm-push.%: helm-package.% ## Push helm chart for the specified chart name.
	@if [ -z "$(filter $*,$(HELM_CHART_NAMES))" ]; then \
    		$(call log_error, Invalid helm package target '$*'); \
    		exit 1; \
	fi
	$(eval CHART_NAME := $(word 1,$(subst ., ,$*)))
	helm push $(HELM_CHARTS_OUTPUT_DIR)/$(CHART_NAME)-$(HELM_CHART_VERSION).tgz $(HELM_OCI_REGISTRY)

.PHONY: helm-push
helm-push: $(addprefix helm-push., $(HELM_CHART_NAMES)) ## Push all helm charts.
