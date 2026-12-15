// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
)

const (
	// annotationRelocatedFrom marks a plane namespace with the namespace it replaces.
	annotationRelocatedFrom = "openriti.dev/relocated-from"
	// annotationService records the type, node ports and external traffic policy of a Service
	// whose node ports were released.
	annotationService = "openriti.dev/migrate-service"
	// annotationOriginalClaim records, on a carried volume, the claim it was carried from.
	annotationOriginalClaim = "openriti.dev/migrate-original-claim"
	// annotationReclaimPolicy records the reclaim policy of a volume while it is carried.
	annotationReclaimPolicy = "openriti.dev/migrate-reclaim-policy"

	helmReleaseName      = "meta.helm.sh/release-name"
	helmReleaseNamespace = "meta.helm.sh/release-namespace"
	labelManagedBy       = "app.kubernetes.io/managed-by"
	labelComponent       = "app.kubernetes.io/component"

	gatewayCAName = "cluster-gateway-ca"
	// planConfigMap holds the releases a relocation uninstalled and has yet to install again.
	planConfigMap = "openriti-migrate-relocation"
	// rollbackConfigMap holds, in an old plane namespace, the releases a relocation moved out
	// of it, as they were, for rollback.
	rollbackConfigMap = "openriti-migrate-rollback"
)

const (
	planeControl       = "control-plane"
	planeData          = "data-plane"
	planeObservability = "observability-plane"
	gatewayKind        = "Gateway"
)

// Planes are the planes Relocate moves.
var Planes = []string{planeControl, planeData, planeObservability}

const modulesRepo = "oci://cr.openchoreo.dev/openchoreo/helm-charts"

// DefaultCharts are the references the charts of releases that share a plane namespace are
// installed from.
var DefaultCharts = map[string]string{
	"kgateway-crds":                       "oci://cr.kgateway.dev/kgateway-dev/charts/kgateway-crds",
	"kgateway":                            "oci://cr.kgateway.dev/kgateway-dev/charts/kgateway",
	"observability-logs-opensearch":       modulesRepo + "/observability-logs-opensearch",
	"observability-logs-openobserve":      modulesRepo + "/observability-logs-openobserve",
	"observability-tracing-opensearch":    modulesRepo + "/observability-tracing-opensearch",
	"observability-tracing-openobserve":   modulesRepo + "/observability-tracing-openobserve",
	"observability-metrics-prometheus":    modulesRepo + "/observability-metrics-prometheus",
	"observability-events-otel-collector": modulesRepo + "/observability-events-otel-collector",
	"finops-opencost":                     "oci://ghcr.io/openchoreo/helm-charts/finops-opencost",
}

// RelocateOptions tunes Relocate.
type RelocateOptions struct {
	// Plane is one of Planes.
	Plane string
	// From and To are the plane's namespaces; they default to openchoreo-PLANE and openriti-PLANE.
	From, To string
	// Release is the name the plane chart is installed under; it defaults to openriti-PLANE.
	Release string
	// Charts maps a chart name to the reference its releases are installed from, over DefaultCharts.
	Charts map[string]string
	// ValuesOut is the file the plane chart's values are written to.
	ValuesOut string
	// Force relocates although the control plane is not frozen.
	Force bool
}

func (o *RelocateOptions) defaults() error {
	if !slices.Contains(Planes, o.Plane) {
		return fmt.Errorf("unknown plane %q: one of %s", o.Plane, strings.Join(Planes, ", "))
	}
	if o.From == "" {
		o.From = "openchoreo-" + o.Plane
	}
	if o.To == "" {
		o.To = "openriti-" + o.Plane
	}
	if o.Release == "" {
		o.Release = "openriti-" + o.Plane
	}
	if o.ValuesOut == "" {
		o.ValuesOut = o.Release + "-values.yaml"
	}
	return nil
}

func (o *RelocateOptions) chart(name string) (string, error) {
	if ref, ok := o.Charts[name]; ok {
		return ref, nil
	}
	if ref, ok := DefaultCharts[name]; ok {
		return ref, nil
	}
	return "", fmt.Errorf("no reference for chart %s; pass --chart %s=REF", name, name)
}

// moduleMove is a release of a plane namespace, other than the plane chart, and how it moves.
type moduleMove struct {
	Release helmRelease    `json:"release"`
	Ref     string         `json:"ref"`
	Values  map[string]any `json:"values"`
	// Adopt moves a release of cluster-scoped objects only, such as CRDs, without deleting them.
	Adopt bool `json:"adopt,omitempty"`
	// Original is the values the operator set on the release, before they were renamed.
	Original map[string]any `json:"original,omitempty"`
	// installOnly marks a move a failed run uninstalled already.
	installOnly bool
}

// Relocate moves a plane's namespace: it copies the inputs the operator created, carries the
// volumes and reinstalls the other releases of the namespace, and writes the values to install
// the OpenRiti plane chart with.
func (m *Migrator) Relocate(ctx context.Context, opts RelocateOptions) error {
	if err := opts.defaults(); err != nil {
		return err
	}
	if err := m.checkFrozen(ctx, opts.Force); err != nil {
		return err
	}
	helm := m.helm()
	rl, err := m.planRelocation(ctx, helm, opts)
	if err != nil {
		return err
	}
	m.printRelocation(rl)
	if err := m.reportReferences(ctx, opts.From); err != nil {
		return err
	}
	if m.opts.DryRun {
		return nil
	}
	if err := m.prepareRelocation(ctx, rl); err != nil {
		return err
	}
	if err := m.moveReleases(ctx, helm, rl); err != nil {
		return err
	}
	if rl.plane != nil {
		if err := m.writePlaneValues(ctx, helm, *rl.plane, rl.moves, opts, opts.ValuesOut); err != nil {
			return err
		}
	}
	m.printf("next: install the %s chart in %s with the values in %s", opts.Release, opts.To, opts.ValuesOut)
	if opts.Plane != planeControl {
		m.printf("then: register the plane's new cluster agent")
	}
	return nil
}

// relocation is what Relocate moves.
type relocation struct {
	opts RelocateOptions
	// newCP is the relocated control plane namespace.
	newCP string
	// moves maps old plane namespaces to new ones, for renaming values.
	moves   map[string]string
	plane   *helmRelease
	modules []moduleMove
	claims  []corev1.PersistentVolumeClaim
}

func (m *Migrator) planRelocation(ctx context.Context, helm helmCLI, opts RelocateOptions) (*relocation, error) {
	moved, err := m.relocatedNamespaces(ctx)
	if err != nil {
		return nil, err
	}
	rl := &relocation{opts: opts, newCP: opts.To, moves: map[string]string{}}
	if opts.Plane != planeControl {
		if rl.newCP = moved[m.opts.ControlPlaneNamespace]; rl.newCP == "" {
			return nil, fmt.Errorf("relocate the control plane first")
		}
	}
	for old, cur := range DefaultNamespaces {
		rl.moves[old] = cur
	}
	for old, cur := range moved {
		rl.moves[old] = cur
	}
	rl.moves[opts.From] = opts.To
	modules := newRenamer(rl.moves, false)

	releases, err := helm.releases(ctx, opts.From)
	if err != nil {
		return nil, err
	}
	for _, r := range releases {
		if r.Chart == "openchoreo-"+opts.Plane {
			rl.plane = &r
			continue
		}
		mv, err := m.planModuleMove(ctx, helm, &opts, r, modules)
		if err != nil {
			return nil, err
		}
		rl.modules = append(rl.modules, mv)
	}
	saved, err := m.loadPlan(ctx, opts.To)
	if err != nil {
		return nil, err
	}
	installed, err := helm.releases(ctx, opts.To)
	if err != nil {
		return nil, err
	}
	named := func(name string) func(helmRelease) bool {
		return func(r helmRelease) bool { return r.Name == name }
	}
	for _, mv := range saved {
		if !slices.ContainsFunc(releases, named(mv.Release.Name)) && !slices.ContainsFunc(installed, named(mv.Release.Name)) {
			mv.installOnly = true
			rl.modules = append(rl.modules, mv)
		}
	}
	claims := &corev1.PersistentVolumeClaimList{}
	if err := m.cp.List(ctx, claims, client.InNamespace(opts.From)); err != nil {
		return nil, err
	}
	rl.claims = claims.Items
	return rl, nil
}

func (m *Migrator) printRelocation(rl *relocation) {
	m.printf("relocating %s to %s", rl.opts.From, rl.opts.To)
	for _, mv := range rl.modules {
		how := "reinstall"
		switch {
		case mv.Adopt:
			how = "adopt"
		case mv.installOnly:
			how = "install, uninstalled by an earlier run,"
		}
		m.printf("  release %s (%s %s): %s from %s", mv.Release.Name, mv.Release.Chart, mv.Release.Version, how, mv.Ref)
	}
	for i := range rl.claims {
		c := &rl.claims[i]
		m.printf("  volume claim %s: carry volume %s as %s", c.Name, c.Spec.VolumeName, carriedClaimName(c, rl.plane))
	}
}

// prepareRelocation creates the new namespace with its inputs, stops what must not run while
// volumes move, and keeps the volumes.
func (m *Migrator) prepareRelocation(ctx context.Context, rl *relocation) error {
	if err := m.ensureNamespace(ctx, rl.opts.From, rl.opts.To); err != nil {
		return err
	}
	if err := m.copyInputs(ctx, rl.opts.From, rl.opts.To); err != nil {
		return err
	}
	if rl.opts.Plane != planeControl {
		if err := m.copyGatewayCA(ctx, rl.newCP, rl.opts.To); err != nil {
			return err
		}
	}
	if err := m.releaseNodePorts(ctx, rl.opts.From); err != nil {
		return err
	}
	if err := m.stopWorkloads(ctx, rl.opts.From, rl.opts.Plane == planeObservability, rl.claims); err != nil {
		return err
	}
	if err := m.labelGateways(ctx, rl.opts.From); err != nil {
		return err
	}
	if rl.plane != nil {
		if err := m.detachReleaseRoutes(ctx, rl.opts.From, rl.plane.Name); err != nil {
			return err
		}
	}
	for _, c := range rl.claims {
		if err := m.retainVolume(ctx, c.Spec.VolumeName); err != nil {
			return err
		}
	}
	if err := m.recordRollback(ctx, rl.opts.From, rl.modules); err != nil {
		return err
	}
	return m.savePlan(ctx, rl.opts.To, rl.modules)
}

// recordRollback keeps, in the old namespace, the releases the relocation moves out of it, as
// they were. A release recorded by an earlier run keeps its record.
func (m *Migrator) recordRollback(ctx context.Context, ns string, modules []moduleMove) error {
	recorded, err := m.loadMoves(ctx, ns, rollbackConfigMap)
	if err != nil {
		return err
	}
	for _, mv := range modules {
		if mv.installOnly || slices.ContainsFunc(recorded, func(r moduleMove) bool { return r.Release.Name == mv.Release.Name }) {
			continue
		}
		recorded = append(recorded, mv)
	}
	return m.saveMoves(ctx, ns, rollbackConfigMap, recorded)
}

// moveReleases adopts or uninstalls the other releases, carries the volumes, and installs the
// uninstalled releases in the new namespace.
func (m *Migrator) moveReleases(ctx context.Context, helm helmCLI, rl *relocation) error {
	for _, mv := range rl.modules {
		switch {
		case mv.Adopt:
			if err := m.adoptRelease(ctx, helm, mv, rl.opts.To); err != nil {
				return err
			}
		case !mv.installOnly:
			m.printf("uninstalling release %s from %s", mv.Release.Name, rl.opts.From)
			if err := helm.uninstall(ctx, mv.Release); err != nil {
				return err
			}
		}
	}
	for i := range rl.claims {
		if err := m.carryClaim(ctx, &rl.claims[i], rl.opts, rl.plane); err != nil {
			return err
		}
	}
	if err := m.bindPendingClaims(ctx, rl.opts.From, rl.opts.To); err != nil {
		return err
	}
	for _, mv := range rl.modules {
		if mv.Adopt {
			continue
		}
		m.printf("installing release %s (%s %s) in %s", mv.Release.Name, mv.Release.Chart, mv.Release.Version, rl.opts.To)
		if err := helm.install(ctx, mv.Release.Name, mv.Ref, mv.Release.Version, rl.opts.To, mv.Values); err != nil {
			return err
		}
	}
	if slices.ContainsFunc(rl.modules, func(mv moduleMove) bool { return mv.Release.Chart == "kgateway" }) {
		if err := m.restartGatewayProxies(ctx, nil); err != nil {
			return err
		}
	}
	if err := m.reportUnroutedReleases(ctx, rl.opts.From, rl.opts.To); err != nil {
		return err
	}
	err := m.cp.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: rl.opts.To, Name: planConfigMap}})
	return client.IgnoreNotFound(err)
}

// restartGatewayProxies rolls the gateway proxies kgateway runs. A proxy reads the address of
// kgateway only when it starts, so without a restart it keeps serving the routes and endpoints
// it had when kgateway moved.
func (m *Migrator) restartGatewayProxies(ctx context.Context, skip map[string]bool) error {
	list := &appsv1.DeploymentList{}
	if err := m.cp.List(ctx, list, client.MatchingLabels{labelManagedBy: "kgateway"}); err != nil {
		return err
	}
	proxies := slices.DeleteFunc(list.Items, func(d appsv1.Deployment) bool { return skip[d.Namespace] })
	now := time.Now().Format(time.RFC3339)
	for i := range proxies {
		d := &proxies[i]
		m.printf("restarting gateway proxy %s/%s", d.Namespace, d.Name)
		patch := client.MergeFrom(d.DeepCopy())
		if d.Spec.Template.Annotations == nil {
			d.Spec.Template.Annotations = map[string]string{}
		}
		d.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = now
		if err := m.cp.Patch(ctx, d, patch, client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("restart gateway proxy %s/%s: %w", d.Namespace, d.Name, err)
		}
	}
	for i := range proxies {
		if err := m.waitRolledOut(ctx, &proxies[i]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Migrator) planModuleMove(ctx context.Context, helm helmCLI, opts *RelocateOptions, r helmRelease, rn *renamer) (moduleMove, error) {
	mv := moduleMove{Release: r}
	var err error
	if mv.Ref, err = opts.chart(r.Chart); err != nil {
		return mv, err
	}
	user, err := helm.values(ctx, r, false)
	if err != nil {
		return mv, err
	}
	all, err := helm.values(ctx, r, true)
	if err != nil {
		return mv, err
	}
	mv.Original = user
	mv.Values = rn.moduleValues(user, all)
	objects, err := helm.manifest(ctx, r)
	if err != nil {
		return mv, err
	}
	mv.Adopt = len(objects) > 0
	for _, obj := range objects {
		u := &unstructured.Unstructured{Object: obj}
		namespaced, err := m.cp.IsObjectNamespaced(u)
		if err != nil {
			return mv, fmt.Errorf("release %s: %s %s: %w", r.Name, u.GetKind(), u.GetName(), err)
		}
		if namespaced {
			mv.Adopt = false
			break
		}
	}
	return mv, nil
}

// relocatedNamespaces maps each relocated namespace to the namespace that replaces it.
func (m *Migrator) relocatedNamespaces(ctx context.Context) (map[string]string, error) {
	list := &corev1.NamespaceList{}
	if err := m.cp.List(ctx, list); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, ns := range list.Items {
		if from := ns.Annotations[annotationRelocatedFrom]; from != "" {
			out[from] = ns.Name
		}
	}
	return out, nil
}

func (m *Migrator) ensureNamespace(ctx context.Context, from, to string) error {
	old := &corev1.Namespace{}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: from}, old); err != nil {
		return fmt.Errorf("namespace %s: %w", from, err)
	}
	ns := &corev1.Namespace{}
	err := m.cp.Get(ctx, client.ObjectKey{Name: to}, ns)
	if apierrors.IsNotFound(err) {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: to, Labels: map[string]string{}}}
		for k, v := range old.Labels {
			if k != corev1.LabelMetadataName {
				ns.Labels[k] = v
			}
		}
		ns.Annotations = map[string]string{annotationRelocatedFrom: from}
		m.printf("creating namespace %s", to)
		return m.cp.Create(ctx, ns, client.FieldOwner(FieldManager))
	}
	if err != nil {
		return err
	}
	if got := ns.Annotations[annotationRelocatedFrom]; got != "" && got != from {
		return fmt.Errorf("namespace %s replaces %s, not %s", to, got, from)
	}
	patch := client.MergeFrom(ns.DeepCopy())
	if ns.Annotations == nil {
		ns.Annotations = map[string]string{}
	}
	ns.Annotations[annotationRelocatedFrom] = from
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	for k, v := range old.Labels {
		if _, ok := ns.Labels[k]; !ok {
			ns.Labels[k] = v
		}
	}
	return m.cp.Patch(ctx, ns, patch, client.FieldOwner(FieldManager))
}

var inputKinds = []schema.GroupVersionKind{
	{Version: "v1", Kind: "Secret"},
	{Version: "v1", Kind: "ConfigMap"},
	{Group: "external-secrets.io", Version: "v1", Kind: "ExternalSecret"},
}

// isInput reports whether an object was created by hand rather than by a chart, a controller
// or cert-manager, and so must be copied to the new namespace.
func isInput(obj *unstructured.Unstructured) bool {
	if len(obj.GetOwnerReferences()) > 0 || obj.GetAnnotations()[helmReleaseName] != "" ||
		obj.GetAnnotations()["cert-manager.io/certificate-name"] != "" {
		return false
	}
	switch obj.GetName() {
	case "kube-root-ca.crt", gatewayCAName:
		return false
	}
	typ, _, _ := unstructured.NestedString(obj.Object, "type")
	return typ != string(corev1.SecretTypeServiceAccountToken) && typ != "helm.sh/release.v1"
}

func (m *Migrator) copyInputs(ctx context.Context, from, to string) error {
	for _, gvk := range inputKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.cp.List(ctx, list, client.InNamespace(from)); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list %s in %s: %w", gvk.Kind, from, err)
		}
		for i := range list.Items {
			old := &list.Items[i]
			if !isInput(old) {
				continue
			}
			obj := &unstructured.Unstructured{Object: map[string]any{}}
			for k, v := range old.Object {
				if k != "metadata" && k != "status" {
					obj.Object[k] = runtimeDeepCopy(v)
				}
			}
			obj.SetName(old.GetName())
			obj.SetNamespace(to)
			obj.SetLabels(old.GetLabels())
			annotations := old.GetAnnotations()
			delete(annotations, annotationLastApplied)
			obj.SetAnnotations(annotations)
			err := m.cp.Create(ctx, obj, client.FieldOwner(FieldManager))
			switch {
			case apierrors.IsAlreadyExists(err):
				m.printf("%s %s/%s exists", gvk.Kind, to, old.GetName())
			case err != nil:
				return fmt.Errorf("copy %s %s/%s: %w", gvk.Kind, from, old.GetName(), err)
			default:
				m.printf("copied %s %s to %s", gvk.Kind, old.GetName(), to)
			}
		}
	}
	return nil
}

// copyGatewayCA gives a plane's new agent the CA of the new control plane's cluster gateway.
func (m *Migrator) copyGatewayCA(ctx context.Context, controlPlane, to string) error {
	secret := &corev1.Secret{}
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: controlPlane, Name: gatewayCAName}, secret); err != nil {
		return fmt.Errorf("secret %s/%s, from the OpenRiti control plane chart: %w", controlPlane, gatewayCAName, err)
	}
	ca := string(secret.Data["ca.crt"])
	if ca == "" {
		return fmt.Errorf("secret %s/%s has no ca.crt", controlPlane, gatewayCAName)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: to, Name: gatewayCAName}}
	err := m.cp.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if apierrors.IsNotFound(err) {
		cm.Data = map[string]string{"ca.crt": ca}
		m.printf("creating ConfigMap %s/%s from the CA of %s", to, gatewayCAName, controlPlane)
		return m.cp.Create(ctx, cm, client.FieldOwner(FieldManager))
	}
	if err != nil {
		return err
	}
	patch := client.MergeFrom(cm.DeepCopy())
	cm.Data = map[string]string{"ca.crt": ca}
	return m.cp.Patch(ctx, cm, patch, client.FieldOwner(FieldManager))
}

// stopWorkloads scales the old namespace's Deployments, then StatefulSets, to zero: all of
// them, or only those that mount a carried volume. Gateway proxies keep serving until the
// gateways are cut over.
func (m *Migrator) stopWorkloads(ctx context.Context, ns string, all bool, claims []corev1.PersistentVolumeClaim) error {
	carried := map[string]bool{}
	for _, c := range claims {
		carried[c.Name] = true
	}
	mounts := func(spec corev1.PodSpec, templates []corev1.PersistentVolumeClaim) bool {
		if all || len(templates) > 0 {
			return true
		}
		for _, v := range spec.Volumes {
			if v.PersistentVolumeClaim != nil && carried[v.PersistentVolumeClaim.ClaimName] {
				return true
			}
		}
		return false
	}
	deployments := &appsv1.DeploymentList{}
	if err := m.cp.List(ctx, deployments, client.InNamespace(ns)); err != nil {
		return err
	}
	var stopped []client.Object
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if ownedByGateway(d) || !mounts(d.Spec.Template.Spec, nil) {
			continue
		}
		if err := m.scaleToZero(ctx, d, &d.Spec.Replicas); err != nil {
			return err
		}
		stopped = append(stopped, d)
	}
	if err := m.waitStopped(ctx, stopped); err != nil {
		return err
	}
	sets := &appsv1.StatefulSetList{}
	if err := m.cp.List(ctx, sets, client.InNamespace(ns)); err != nil {
		return err
	}
	stopped = nil
	for i := range sets.Items {
		s := &sets.Items[i]
		if !mounts(s.Spec.Template.Spec, s.Spec.VolumeClaimTemplates) {
			continue
		}
		if err := m.scaleToZero(ctx, s, &s.Spec.Replicas); err != nil {
			return err
		}
		stopped = append(stopped, s)
	}
	return m.waitStopped(ctx, stopped)
}

// releaseNodePorts turns the NodePort Services of the old namespace into ClusterIP ones, so
// that the new plane chart can claim the same node ports. The type they had is recorded.
func (m *Migrator) releaseNodePorts(ctx context.Context, ns string) error {
	services := &corev1.ServiceList{}
	if err := m.cp.List(ctx, services, client.InNamespace(ns)); err != nil {
		return err
	}
	for i := range services.Items {
		svc := &services.Items[i]
		if svc.Spec.Type != corev1.ServiceTypeNodePort {
			continue
		}
		m.printf("releasing the node ports of service %s/%s", svc.Namespace, svc.Name)
		patch := client.MergeFrom(svc.DeepCopy())
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		recorded, err := json.Marshal(releasedService{
			Type: svc.Spec.Type, ExternalTrafficPolicy: svc.Spec.ExternalTrafficPolicy, Ports: svc.Spec.Ports,
		})
		if err != nil {
			return err
		}
		svc.Annotations[annotationService] = string(recorded)
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.ExternalTrafficPolicy = ""
		for j := range svc.Spec.Ports {
			svc.Spec.Ports[j].NodePort = 0
		}
		if err := m.cp.Patch(ctx, svc, patch, client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("service %s/%s: %w", svc.Namespace, svc.Name, err)
		}
	}
	return nil
}

// releasedService is what releaseNodePorts changed on a Service.
type releasedService struct {
	Type                  corev1.ServiceType                  `json:"type"`
	ExternalTrafficPolicy corev1.ServiceExternalTrafficPolicy `json:"externalTrafficPolicy,omitempty"`
	Ports                 []corev1.ServicePort                `json:"ports"`
}

func workloadKind(obj client.Object) string {
	if _, ok := obj.(*appsv1.StatefulSet); ok {
		return "statefulset"
	}
	return "deployment"
}

func ownedByGateway(obj client.Object) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == gatewayKind {
			return true
		}
	}
	return false
}

// scaleToZero records a workload's replicas and scales it to zero.
func (m *Migrator) scaleToZero(ctx context.Context, obj client.Object, replicas **int32) error {
	n := ptr.Deref(*replicas, 1)
	if n == 0 {
		return nil
	}
	m.printf("scaling %s %s/%s from %d to 0", workloadKind(obj), obj.GetNamespace(), obj.GetName(), n)
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[annotationReplicas] = strconv.Itoa(int(n))
	obj.SetAnnotations(annotations)
	*replicas = ptr.To[int32](0)
	return m.cp.Patch(ctx, obj, patch, client.FieldOwner(FieldManager))
}

// scaleBack restores the replicas scaleToZero recorded.
func (m *Migrator) scaleBack(ctx context.Context, obj client.Object, replicas **int32) error {
	recorded, ok := obj.GetAnnotations()[annotationReplicas]
	if !ok {
		return nil
	}
	n, err := strconv.ParseInt(recorded, 10, 32)
	if err != nil {
		return fmt.Errorf("%s/%s: annotation %s: %w", obj.GetNamespace(), obj.GetName(), annotationReplicas, err)
	}
	m.printf("scaling %s %s/%s back to %d", workloadKind(obj), obj.GetNamespace(), obj.GetName(), n)
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	annotations := obj.GetAnnotations()
	delete(annotations, annotationReplicas)
	obj.SetAnnotations(annotations)
	*replicas = ptr.To(int32(n))
	return m.cp.Patch(ctx, obj, patch, client.FieldOwner(FieldManager))
}

func (m *Migrator) waitStopped(ctx context.Context, workloads []client.Object) error {
	for _, obj := range workloads {
		var selector *metav1.LabelSelector
		switch w := obj.(type) {
		case *appsv1.Deployment:
			selector = w.Spec.Selector
		case *appsv1.StatefulSet:
			selector = w.Spec.Selector
		}
		sel, err := metav1.LabelSelectorAsSelector(selector)
		if err != nil {
			return err
		}
		what := fmt.Sprintf("the pods of %s/%s to stop", obj.GetNamespace(), obj.GetName())
		if err := m.wait(ctx, what, func(ctx context.Context) (bool, error) {
			pods := &corev1.PodList{}
			if err := m.cp.List(ctx, pods, client.InNamespace(obj.GetNamespace()), client.MatchingLabelsSelector{Selector: sel}); err != nil {
				return false, err
			}
			return len(pods.Items) == 0, nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// retainVolume keeps a volume when its claim is deleted.
func (m *Migrator) retainVolume(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	pv := &corev1.PersistentVolume{}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: name}, pv); err != nil {
		return fmt.Errorf("volume %s: %w", name, err)
	}
	if pv.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimRetain {
		return nil
	}
	patch := client.MergeFrom(pv.DeepCopy())
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[annotationReclaimPolicy] = string(pv.Spec.PersistentVolumeReclaimPolicy)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
	m.printf("retaining volume %s", name)
	return m.cp.Patch(ctx, pv, patch, client.FieldOwner(FieldManager))
}

// carriedClaimName is the name a claim gets in the new namespace: the plane chart renamed its
// openchoreo- objects.
func carriedClaimName(c *corev1.PersistentVolumeClaim, plane *helmRelease) string {
	if plane != nil && c.Annotations[helmReleaseName] == plane.Name {
		if rest, ok := strings.CutPrefix(c.Name, "openchoreo-"); ok {
			return "openriti-" + rest
		}
	}
	return c.Name
}

// carryClaim moves a claim to the new namespace with its volume: the new claim is created for
// the volume, the old one deleted, and the volume bound to the new one. A claim of the plane
// chart is made adoptable by the new plane release.
func (m *Migrator) carryClaim(ctx context.Context, old *corev1.PersistentVolumeClaim, opts RelocateOptions, plane *helmRelease) error {
	pvName := old.Spec.VolumeName
	if pvName == "" {
		m.printf("volume claim %s/%s is not bound, skipped", old.Namespace, old.Name)
		return nil
	}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Namespace: opts.To, Name: carriedClaimName(old, plane), Labels: map[string]string{}, Annotations: map[string]string{},
	}}
	for k, v := range old.Labels {
		claim.Labels[k] = v
	}
	if release := old.Annotations[helmReleaseName]; release != "" {
		if plane != nil && release == plane.Name {
			release = opts.Release
		}
		claim.Labels[labelManagedBy] = "Helm"
		claim.Annotations[helmReleaseName] = release
		claim.Annotations[helmReleaseNamespace] = opts.To
	}
	pv := &corev1.PersistentVolume{}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: pvName}, pv); err != nil {
		return fmt.Errorf("volume %s: %w", pvName, err)
	}
	if err := m.recordOriginalClaim(ctx, pv, old); err != nil {
		return err
	}
	claim.Spec = corev1.PersistentVolumeClaimSpec{
		AccessModes:      old.Spec.AccessModes,
		StorageClassName: old.Spec.StorageClassName,
		VolumeMode:       old.Spec.VolumeMode,
		VolumeName:       pvName,
		Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: pv.Spec.Capacity[corev1.ResourceStorage]},
		},
	}
	m.printf("carrying volume %s from claim %s/%s to %s/%s", pvName, old.Namespace, old.Name, claim.Namespace, claim.Name)
	if err := m.cp.Create(ctx, claim, client.FieldOwner(FieldManager)); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create claim %s/%s: %w", claim.Namespace, claim.Name, err)
		}
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
			return err
		}
	}
	if err := client.IgnoreNotFound(m.cp.Delete(ctx, old)); err != nil {
		return fmt.Errorf("delete claim %s/%s: %w", old.Namespace, old.Name, err)
	}
	if err := m.wait(ctx, "claim "+old.Namespace+"/"+old.Name+" to be deleted", func(ctx context.Context) (bool, error) {
		err := m.cp.Get(ctx, client.ObjectKeyFromObject(old), &corev1.PersistentVolumeClaim{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}); err != nil {
		return err
	}
	return m.bindVolume(ctx, pvName, claim)
}

// recordOriginalClaim keeps, on a volume, the claim it is carried from, for rollback. A volume
// carried before keeps its first record.
func (m *Migrator) recordOriginalClaim(ctx context.Context, pv *corev1.PersistentVolume, old *corev1.PersistentVolumeClaim) error {
	if _, ok := pv.Annotations[annotationOriginalClaim]; ok {
		return nil
	}
	original := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Namespace: old.Namespace, Name: old.Name, Labels: old.Labels, Annotations: map[string]string{},
	}, Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes: old.Spec.AccessModes, StorageClassName: old.Spec.StorageClassName,
		VolumeMode: old.Spec.VolumeMode, Resources: old.Spec.Resources,
	}}
	for k, v := range old.Annotations {
		if k != annotationLastApplied && !strings.HasPrefix(k, "pv.kubernetes.io/") {
			original.Annotations[k] = v
		}
	}
	data, err := json.Marshal(original)
	if err != nil {
		return err
	}
	patch := client.MergeFrom(pv.DeepCopy())
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[annotationOriginalClaim] = string(data)
	return m.cp.Patch(ctx, pv, patch, client.FieldOwner(FieldManager))
}

// bindPendingClaims binds the claims an earlier run created but did not bind, once their
// old claims are gone.
func (m *Migrator) bindPendingClaims(ctx context.Context, from, to string) error {
	claims := &corev1.PersistentVolumeClaimList{}
	if err := m.cp.List(ctx, claims, client.InNamespace(to)); err != nil {
		return err
	}
	for i := range claims.Items {
		c := &claims.Items[i]
		if c.Status.Phase != corev1.ClaimPending || c.Spec.VolumeName == "" {
			continue
		}
		pv := &corev1.PersistentVolume{}
		if err := m.cp.Get(ctx, client.ObjectKey{Name: c.Spec.VolumeName}, pv); err != nil {
			return fmt.Errorf("volume %s: %w", c.Spec.VolumeName, err)
		}
		if ref := pv.Spec.ClaimRef; ref != nil && ref.Namespace == from {
			err := m.cp.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &corev1.PersistentVolumeClaim{})
			if err == nil {
				return fmt.Errorf("claim %s/%s still holds volume %s", ref.Namespace, ref.Name, pv.Name)
			}
			if !apierrors.IsNotFound(err) {
				return err
			}
		}
		if err := m.bindVolume(ctx, pv.Name, c); err != nil {
			return err
		}
	}
	return nil
}

func (m *Migrator) loadPlan(ctx context.Context, ns string) ([]moduleMove, error) {
	return m.loadMoves(ctx, ns, planConfigMap)
}

// savePlan records the releases to install, so that a run that fails after uninstalling one
// installs it again.
func (m *Migrator) savePlan(ctx context.Context, ns string, moves []moduleMove) error {
	var keep []moduleMove
	for _, mv := range moves {
		if !mv.Adopt {
			keep = append(keep, mv)
		}
	}
	return m.saveMoves(ctx, ns, planConfigMap, keep)
}

func (m *Migrator) loadMoves(ctx context.Context, ns, name string) ([]moduleMove, error) {
	cm := &corev1.ConfigMap{}
	err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var moves []moduleMove
	if err := json.Unmarshal([]byte(cm.Data["releases"]), &moves); err != nil {
		return nil, fmt.Errorf("configmap %s/%s: %w", ns, name, err)
	}
	return moves, nil
}

func (m *Migrator) saveMoves(ctx context.Context, ns, name string, moves []moduleMove) error {
	data, err := json.Marshal(moves)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	err = m.cp.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if apierrors.IsNotFound(err) {
		cm.Data = map[string]string{"releases": string(data)}
		return m.cp.Create(ctx, cm, client.FieldOwner(FieldManager))
	}
	if err != nil {
		return err
	}
	patch := client.MergeFrom(cm.DeepCopy())
	cm.Data = map[string]string{"releases": string(data)}
	return m.cp.Patch(ctx, cm, patch, client.FieldOwner(FieldManager))
}

// bindVolume binds a released volume to a claim, then restores its reclaim policy.
func (m *Migrator) bindVolume(ctx context.Context, pvName string, claim *corev1.PersistentVolumeClaim) error {
	ref, err := json.Marshal(map[string]any{"spec": map[string]any{"claimRef": map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"namespace": claim.Namespace, "name": claim.Name, "uid": claim.UID, "resourceVersion": nil,
	}}})
	if err != nil {
		return err
	}
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}}
	if err := m.cp.Patch(ctx, pv, client.RawPatch(types.MergePatchType, ref), client.FieldOwner(FieldManager)); err != nil {
		return fmt.Errorf("bind volume %s: %w", pvName, err)
	}
	if err := m.wait(ctx, "claim "+claim.Namespace+"/"+claim.Name+" to bind", func(ctx context.Context) (bool, error) {
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
			return false, err
		}
		return claim.Status.Phase == corev1.ClaimBound, nil
	}); err != nil {
		return err
	}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: pvName}, pv); err != nil {
		return err
	}
	policy, ok := pv.Annotations[annotationReclaimPolicy]
	if !ok {
		return nil
	}
	patch := client.MergeFrom(pv.DeepCopy())
	delete(pv.Annotations, annotationReclaimPolicy)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimPolicy(policy)
	return m.cp.Patch(ctx, pv, patch, client.FieldOwner(FieldManager))
}

// adoptRelease moves a release of cluster-scoped objects: the objects are marked as the new
// release's, which is installed over them, and the old release's records are dropped, so
// that nothing uninstalls them with the old release.
func (m *Migrator) adoptRelease(ctx context.Context, helm helmCLI, mv moduleMove, to string) error {
	objects, err := helm.manifest(ctx, mv.Release)
	if err != nil {
		return err
	}
	body := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, helmReleaseNamespace, to))
	for _, obj := range objects {
		u := &unstructured.Unstructured{Object: obj}
		if err := m.cp.Patch(ctx, u, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("release %s: %s %s: %w", mv.Release.Name, u.GetKind(), u.GetName(), err)
		}
	}
	m.printf("adopting release %s (%s %s) into %s", mv.Release.Name, mv.Release.Chart, mv.Release.Version, to)
	if err := helm.install(ctx, mv.Release.Name, mv.Ref, mv.Release.Version, to, mv.Values); err != nil {
		return err
	}
	return m.cp.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(mv.Release.Namespace),
		client.MatchingLabels{"owner": "helm", "name": mv.Release.Name})
}

// writePlaneValues writes the values the plane release was installed with, renamed for the
// OpenRiti chart, with the chart writing the openchoreo.dev label keys as well.
func (m *Migrator) writePlaneValues(ctx context.Context, helm helmCLI, plane helmRelease, moves map[string]string,
	opts RelocateOptions, path string) error {
	user, err := helm.values(ctx, plane, false)
	if err != nil {
		return err
	}
	values, _ := newRenamer(moves, true).value(user).(map[string]any)
	if values == nil {
		values = map[string]any{}
	}
	setPath(values, []string{"global", "legacyLabelKeys"}, true)
	if err := m.gatewayValues(ctx, values, opts.Plane, opts.From); err != nil {
		return err
	}
	data, err := yaml.Marshal(values)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("# Values of release %s (chart %s), renamed for OpenRiti.\n", plane.Name, plane.Version)
	if err := os.WriteFile(path, append([]byte(header), data...), 0o600); err != nil {
		return err
	}
	m.printf("wrote the values of release %s to %s", plane.Name, path)
	return nil
}

// gatewayValues makes the OpenRiti plane chart route through the gateway the old plane release
// created, which stays in the old namespace, instead of creating one of its own.
func (m *Migrator) gatewayValues(ctx context.Context, values map[string]any, plane, from string) error {
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	err := m.cp.Get(ctx, client.ObjectKey{Namespace: from, Name: gatewayName}, gw)
	if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		m.printf("%s holds no %s gateway: the chart creates its own, and routes through it", from, gatewayName)
		return nil
	}
	if err != nil {
		return fmt.Errorf("gateway %s/%s: %w", from, gatewayName, err)
	}
	setPath(values, []string{"gateway", "enabled"}, false)
	if plane != planeData {
		// The data plane chart has no routes of its own; the data planes and environments
		// name the gateway their workloads route through.
		setPath(values, []string{"gateway", "parentRef"}, map[string]any{"name": gatewayName, "namespace": from})
	}
	return nil
}

// reportUnroutedReleases lists the routes in the new namespace that name a Gateway there,
// which holds none: a release installed again there with its values renamed routes through
// the new namespace, but the gateways stay in the old one.
func (m *Migrator) reportUnroutedReleases(ctx context.Context, from, to string) error {
	gateways, err := m.gatewaysIn(ctx, to)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for i := range gateways {
		present[gateways[i].GetName()] = true
	}
	for _, gvk := range routeGVKs {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.cp.List(ctx, list, client.InNamespace(to)); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list %s in %s: %w", gvk.Kind, to, err)
		}
		for i := range list.Items {
			r := &list.Items[i]
			refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
			for _, ref := range refs {
				rm, _ := ref.(map[string]any)
				name, _ := rm["name"].(string)
				if namesGatewayIn(ref, to) && !present[name] {
					m.printf("warning: %s %s/%s routes through gateway %s/%s, which does not exist; the gateways stay in %s: "+
						"set the gateway namespace of release %s to %s", gvk.Kind, to, r.GetName(), to, name, from,
						r.GetAnnotations()[helmReleaseName], from)
				}
			}
		}
	}
	return nil
}

// reportReferences lists the workloads and bindings whose specs name the old namespace, such
// as the address of a collector in it. They keep working until the old namespace is deleted.
func (m *Migrator) reportReferences(ctx context.Context, ns string) error {
	re := regexp.MustCompile(`(^|[^a-z0-9-])` + regexp.QuoteMeta(ns) + `($|[^a-z0-9-])`)
	lists := []client.ObjectList{&openchoreov1alpha1.WorkloadList{}, &openchoreov1alpha1.ReleaseBindingList{}}
	var found []string
	for _, list := range lists {
		if err := m.cp.List(ctx, list); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return err
		}
		items, err := apimeta.ExtractList(list)
		if err != nil {
			return err
		}
		for _, item := range items {
			obj := item.(client.Object)
			data, err := json.Marshal(item)
			if err != nil {
				return err
			}
			if re.Match(data) {
				found = append(found, fmt.Sprintf("%T %s/%s", obj, obj.GetNamespace(), obj.GetName()))
			}
		}
	}
	if len(found) > 0 {
		m.printf("these name the namespace %s; repoint them before it is deleted:", ns)
		for _, f := range found {
			m.printf("  %s", strings.TrimPrefix(f, "*v1alpha1."))
		}
	}
	return nil
}
