// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/controller"
)

const (
	gatewayGroup = "gateway.networking.k8s.io"
	// managerContainer is the container of the controller manager Deployment.
	managerContainer = "manager"
	// annotationGatewayOverrides lists the gateway settings of an environment, such as
	// ingress.external, that gateways set from its data plane's when it moved the environment.
	annotationGatewayOverrides = "openriti.dev/migrate-gateway-overrides"
	// annotationParentRefs holds the parentRefs a route that no release applies had before
	// gateways attached it to the new gateways, for rollback.
	annotationParentRefs = "openriti.dev/migrate-parent-refs"
	// gatewaysConfigMap holds, in an old plane namespace, the gateways gateways deleted there.
	gatewaysConfigMap = "openriti-migrate-gateways"
)

var (
	gatewayGVK = schema.GroupVersionKind{Group: gatewayGroup, Version: "v1", Kind: gatewayKind}
	routeGVKs  = []schema.GroupVersionKind{
		{Group: gatewayGroup, Version: "v1", Kind: "HTTPRoute"},
		{Group: gatewayGroup, Version: "v1", Kind: "GRPCRoute"},
		{Group: gatewayGroup, Version: "v1alpha2", Kind: "TCPRoute"},
		{Group: gatewayGroup, Version: "v1alpha2", Kind: "TLSRoute"},
	}
	planeKindsWithAgent = []string{
		"ClusterDataPlane", "DataPlane", "ClusterObservabilityPlane", "ObservabilityPlane",
		"ClusterWorkflowPlane", "WorkflowPlane",
	}
)

// Register trusts a plane's new cluster agent: it writes the agent's CA into the plane
// resource, and scales down the agent of the namespace the agent's namespace replaces.
func (m *Migrator) Register(ctx context.Context, plane, agentNamespace string) error {
	parts := strings.Split(plane, "/")
	if len(parts) < 2 || len(parts) > 3 || !slices.Contains(planeKindsWithAgent, parts[0]) {
		return fmt.Errorf("plane %q: want KIND/[NAMESPACE/]NAME, KIND one of %s", plane, strings.Join(planeKindsWithAgent, ", "))
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(parts[0]))
	key := client.ObjectKey{Name: parts[len(parts)-1]}
	if len(parts) == 3 {
		key.Namespace = parts[1]
	}
	if err := m.cp.Get(ctx, key, obj); err != nil {
		return fmt.Errorf("%s: %w", plane, err)
	}
	var ca string
	if err := m.wait(ctx, "the CA of the agent in "+agentNamespace, func(ctx context.Context) (bool, error) {
		secret := &corev1.Secret{}
		err := m.cp.Get(ctx, client.ObjectKey{Namespace: agentNamespace, Name: "cluster-agent-tls"}, secret)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		ca = string(secret.Data["ca.crt"])
		return ca != "", err
	}); err != nil {
		return err
	}
	current, _, _ := unstructured.NestedString(obj.Object, "spec", "clusterAgent", "clientCA", "value")
	if current != ca {
		m.printf("trusting the agent in %s for %s", agentNamespace, plane)
		if !m.opts.DryRun {
			body, err := json.Marshal(map[string]any{"spec": map[string]any{"clusterAgent": map[string]any{
				"clientCA": map[string]any{"value": ca, "secretKeyRef": nil},
			}}})
			if err != nil {
				return err
			}
			if err := m.cp.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
				return fmt.Errorf("%s: %w", plane, err)
			}
		}
	}
	ns := &corev1.Namespace{}
	if err := m.cp.Get(ctx, client.ObjectKey{Name: agentNamespace}, ns); err != nil {
		return err
	}
	from := ns.Annotations[annotationRelocatedFrom]
	if from == "" || m.opts.DryRun {
		return nil
	}
	agents := &appsv1.DeploymentList{}
	if err := m.cp.List(ctx, agents, client.InNamespace(from), client.MatchingLabels{labelComponent: "cluster-agent"}); err != nil {
		return err
	}
	for i := range agents.Items {
		if err := m.scaleToZero(ctx, &agents.Items[i], &agents.Items[i].Spec.Replicas); err != nil {
			return err
		}
	}
	return nil
}

// GatewaysOptions tunes Gateways.
type GatewaysOptions struct {
	// Prepare stops while the routes are served by both gateways, so that DNS can move to
	// the new gateways' addresses first.
	Prepare bool
	// Platform moves only the gateways that no data plane or environment routes through:
	// those of the control plane and the observability planes.
	Platform bool
	// Namespace and Environment move only the gateways of one environment. The old gateways
	// stay for the environments that still use them.
	Namespace   string
	Environment string
	// Revert, with Environment, moves the environment back to the old gateways.
	Revert bool
}

func (o GatewaysOptions) validate() error {
	switch {
	case o.Platform && o.Environment != "":
		return fmt.Errorf("--platform and --environment select different gateways; pass one")
	case o.Revert && o.Environment == "":
		return fmt.Errorf("--revert moves one environment back: pass --environment")
	case o.Environment != "" && o.Namespace == "":
		return fmt.Errorf("--environment needs the environment's --namespace")
	}
	return nil
}

// gatewayMove is a gateway of a relocated namespace that has a counterpart in the new one,
// or, when an environment moves back, the other way round.
type gatewayMove struct {
	name, from, to string
}

// cutover is a set of gateway moves and the releases whose routes move with them.
type cutover struct {
	// what names the cutover in messages.
	what  string
	moves []gatewayMove
	// inScope selects the releases whose routes move; nil selects every release.
	inScope func(*openchoreov1alpha1.RenderedRelease) bool
	// allRoutes also moves the routes that no release applies.
	allRoutes bool
	// retire deletes the gateways moved from, once no route needs them.
	retire bool
	// repoint points the plane resources at the gateways moved to, so that the bindings
	// render their releases for them.
	repoint func(context.Context) error
	// needAddress requires the gateways moved to to serve at an address of their own before
	// any route moves, since the gateways moved from keep serving the other routes.
	needAddress bool
	moved       map[string]string
}

// Gateways moves routes from the gateways of the relocated namespaces to the new ones. With
// Platform it moves the control plane's and observability planes' gateways, which serve the
// API, the portal and the observer. With Environment it moves one environment's routes, and
// can move them back. Without either it moves every route left, deletes the old gateways and
// points the data planes at the new ones.
//
// The releases whose routes move are held while their routes are attached to both gateways
// and the bindings render them again for the new gateways; the hold is then lifted, and their
// controller applies them, which detaches their routes from the old gateways.
func (m *Migrator) Gateways(ctx context.Context, opts GatewaysOptions) error {
	if err := opts.validate(); err != nil {
		return err
	}
	moved, err := m.relocatedNamespaces(ctx)
	if err != nil {
		return err
	}
	if moved[m.opts.ControlPlaneNamespace] == "" {
		return fmt.Errorf("relocate the control plane first")
	}
	all, err := m.gatewayMoves(ctx, moved)
	if err != nil {
		return err
	}
	if opts.Environment != "" {
		return m.environmentCutover(ctx, opts, moved)
	}
	planeGateways, err := m.planeGateways(ctx)
	if err != nil {
		return err
	}
	if opts.Platform {
		platform, err := m.platformNamespaces(ctx)
		if err != nil {
			return err
		}
		var moves []gatewayMove
		for _, mv := range all {
			named := planeGateways[mv.from+"/"+mv.name] || planeGateways[mv.to+"/"+mv.name]
			if platform[mv.from] && !named {
				moves = append(moves, mv)
			}
		}
		return m.runCutover(ctx, cutover{
			what: "the platform gateways", moves: moves, allRoutes: true, retire: true, moved: moved,
		}, opts.Prepare)
	}
	return m.runCutover(ctx, cutover{
		what: "every gateway", moves: all, allRoutes: true, retire: true, moved: moved,
		repoint: func(ctx context.Context) error { return m.repointPlanes(ctx, moved) },
	}, opts.Prepare)
}

// runCutover moves the routes of a cutover: it holds the releases whose routes move, attaches
// every route to the gateways moved to as well, and, unless it prepares, points the planes at
// those gateways, waits until the held releases are rendered for them, retires the gateways
// moved from, and lifts the holds. Run again, it picks up where it stopped.
func (m *Migrator) runCutover(ctx context.Context, c cutover, prepare bool) error {
	if len(c.moves) == 0 {
		m.printf("%s: no gateway to move", c.what)
		return nil
	}
	for _, mv := range c.moves {
		m.printf("gateway %s/%s moves to %s/%s", mv.from, mv.name, mv.to, mv.name)
	}
	held, err := m.cutoverReleases(ctx, c)
	if err != nil {
		return err
	}
	if c.needAddress {
		if err := m.checkAddresses(ctx, c.moves); err != nil {
			return err
		}
	}
	m.printf("%d releases route to the gateways that move", len(held))
	if m.opts.DryRun {
		return nil
	}
	a, err := m.attachBoth(ctx, c, held)
	if err != nil {
		return err
	}
	if prepare {
		for _, mv := range c.moves {
			m.printf("gateway %s/%s serves at %s", mv.to, mv.name, m.gatewayAddresses(ctx, mv.to, mv.name))
		}
		m.printf("routes are served by both gateways and %d releases are held; run gateways again to finish", len(held))
		return nil
	}
	if err := m.finishCutover(ctx, c, held, a); err != nil {
		return err
	}
	m.printf("%s: routes moved", c.what)
	return nil
}

// attachment is the routes a cutover attached to both gateways.
type attachment struct {
	routes []*unstructured.Unstructured
	// released are the routes of the held releases, and appliedByRelease those of every
	// release, by routeKey.
	released, appliedByRelease map[string]bool
}

// attachBoth holds the releases of a cutover and attaches its routes to the gateways moved to
// as well, then waits until those gateways accept them.
func (m *Migrator) attachBoth(ctx context.Context, c cutover, held []*openchoreov1alpha1.RenderedRelease) (attachment, error) {
	a := attachment{released: map[string]bool{}}
	for _, rr := range held {
		if err := m.hold(ctx, rr, holderGateways); err != nil {
			return a, err
		}
		for _, r := range renderedRoutes(rr) {
			a.released[routeKey(r)] = true
		}
	}
	routes, err := m.routesOf(ctx, c.moves, c.moved)
	if err != nil {
		return a, err
	}
	if !c.allRoutes {
		routes = slices.DeleteFunc(routes, func(r *unstructured.Unstructured) bool { return !a.released[routeKey(r)] })
	}
	a.routes = routes
	if a.appliedByRelease, err = m.releaseRoutes(ctx); err != nil {
		return a, err
	}
	for _, r := range routes {
		if err := m.addParents(ctx, r, c.moves, !a.appliedByRelease[routeKey(r)]); err != nil {
			return a, err
		}
	}
	for _, r := range routes {
		if err := m.waitAccepted(ctx, r, c.moves); err != nil {
			return a, err
		}
	}
	return a, nil
}

// finishCutover points the planes at the gateways moved to, waits until the held releases are
// rendered for them, retires the gateways moved from, detaches the routes no release applies,
// and lifts the holds, so that the releases detach their own routes.
func (m *Migrator) finishCutover(ctx context.Context, c cutover, held []*openchoreov1alpha1.RenderedRelease, a attachment) error {
	if c.repoint != nil {
		if err := c.repoint(ctx); err != nil {
			return err
		}
	}
	if err := m.waitReleasesRendered(ctx, held, c.moves); err != nil {
		return err
	}
	if c.retire {
		if err := m.retireOldGateways(ctx, c.moves); err != nil {
			return err
		}
	}
	if c.allRoutes {
		for _, r := range a.routes {
			if a.appliedByRelease[routeKey(r)] {
				continue
			}
			if err := m.dropOldParents(ctx, r, c.moves); err != nil {
				return err
			}
		}
	}
	for _, rr := range held {
		if err := m.release(ctx, rr, holderGateways); err != nil {
			return err
		}
	}
	return m.waitRoutesDetached(ctx, a.routes, a.released, c.moves)
}

// cutoverReleases returns the releases in a cutover's scope that route to a gateway it moves
// from, and those an earlier run of the same cutover holds: they route to a gateway it moves
// from or to. Releases another cutover holds, such as an environment's prepared one, are left
// to it.
func (m *Migrator) cutoverReleases(ctx context.Context, c cutover) ([]*openchoreov1alpha1.RenderedRelease, error) {
	back := make([]gatewayMove, len(c.moves))
	for i, mv := range c.moves {
		back[i] = gatewayMove{name: mv.name, from: mv.to, to: mv.from}
	}
	list := &openchoreov1alpha1.RenderedReleaseList{}
	if err := m.cp.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list RenderedReleases: %w", err)
	}
	var out []*openchoreov1alpha1.RenderedRelease
	for i := range list.Items {
		rr := &list.Items[i]
		if c.inScope != nil && !c.inScope(rr) {
			continue
		}
		routesToMove := slices.ContainsFunc(renderedRoutes(rr), func(r *unstructured.Unstructured) bool { return namesMove(r, c.moves) })
		switch heldBy(rr) {
		case holderGateways:
			moved := slices.ContainsFunc(renderedRoutes(rr), func(r *unstructured.Unstructured) bool { return namesMove(r, back) })
			if !routesToMove && !moved {
				continue
			}
		case "":
			if !routesToMove {
				continue
			}
		default:
			if routesToMove {
				return nil, fmt.Errorf("RenderedRelease %s is held by %s; finish it first", objectKey(rr), heldBy(rr))
			}
			continue
		}
		out = append(out, rr)
	}
	return out, nil
}

// environmentCutover moves the routes of one environment to the new gateways, or back. The
// environment gets gateway settings of its own that name the gateways it moves to; the
// settings it falls back on from its data plane are recorded, so that moving back, or the
// final cutover, removes them.
func (m *Migrator) environmentCutover(ctx context.Context, opts GatewaysOptions, moved map[string]string) error {
	env := &openchoreov1alpha1.Environment{}
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: opts.Environment}, env); err != nil {
		return fmt.Errorf("environment %s/%s: %w", opts.Namespace, opts.Environment, err)
	}
	dp, err := controller.GetDataPlaneFromRef(ctx, m.cp, env.Namespace, env.Spec.DataPlaneRef)
	if err != nil {
		return fmt.Errorf("data plane of environment %s/%s: %w", env.Namespace, env.Name, err)
	}
	dpGateway := dp.ToDataPlane().Spec.Gateway
	back := map[string]string{}
	for from, to := range moved {
		back[to] = from
	}
	var moves []gatewayMove
	for _, slot := range gatewaySlots {
		ep := slot.get(&env.Spec.Gateway)
		if ep == nil {
			ep = slot.get(&dpGateway)
		}
		if ep == nil {
			continue
		}
		var mv gatewayMove
		switch old, cur := back[ep.Namespace], moved[ep.Namespace]; {
		case cur != "" && !opts.Revert:
			mv = gatewayMove{name: ep.Name, from: ep.Namespace, to: cur}
		case old != "" && !opts.Revert:
			mv = gatewayMove{name: ep.Name, from: old, to: ep.Namespace} // moved by an earlier run
		case old != "" && opts.Revert:
			mv = gatewayMove{name: ep.Name, from: ep.Namespace, to: old}
		case cur != "" && opts.Revert:
			mv = gatewayMove{name: ep.Name, from: cur, to: ep.Namespace} // moved back by an earlier run
		default:
			continue
		}
		if !slices.Contains(moves, mv) {
			moves = append(moves, mv)
		}
	}
	key := env.Namespace + "/" + env.Name
	what := "environment " + key
	if opts.Revert {
		what += ", moving back"
	}
	return m.runCutover(ctx, cutover{
		what:  what,
		moves: moves,
		inScope: func(rr *openchoreov1alpha1.RenderedRelease) bool {
			return rr.Namespace == env.Namespace && rr.Spec.EnvironmentName == env.Name &&
				rr.Spec.TargetPlane != targetPlaneObservability
		},
		needAddress: true,
		moved:       moved,
		repoint: func(ctx context.Context) error {
			return m.pointEnvironment(ctx, client.ObjectKeyFromObject(env), moved, back, opts.Revert)
		},
	}, opts.Prepare)
}

// gatewaySlot is one of the gateway endpoints of a GatewaySpec.
type gatewaySlot struct {
	name string
	get  func(*openchoreov1alpha1.GatewaySpec) *openchoreov1alpha1.GatewayEndpointSpec
	set  func(*openchoreov1alpha1.GatewaySpec, *openchoreov1alpha1.GatewayEndpointSpec)
}

func networkSlot(name string, network func(*openchoreov1alpha1.GatewaySpec) **openchoreov1alpha1.GatewayNetworkSpec,
	internal bool) gatewaySlot {
	endpoint := func(n *openchoreov1alpha1.GatewayNetworkSpec) **openchoreov1alpha1.GatewayEndpointSpec {
		if internal {
			return &n.Internal
		}
		return &n.External
	}
	return gatewaySlot{
		name: name,
		get: func(g *openchoreov1alpha1.GatewaySpec) *openchoreov1alpha1.GatewayEndpointSpec {
			n := *network(g)
			if n == nil {
				return nil
			}
			return *endpoint(n)
		},
		set: func(g *openchoreov1alpha1.GatewaySpec, ep *openchoreov1alpha1.GatewayEndpointSpec) {
			n := network(g)
			if *n == nil {
				if ep == nil {
					return
				}
				*n = &openchoreov1alpha1.GatewayNetworkSpec{}
			}
			*endpoint(*n) = ep
			if (*n).External == nil && (*n).Internal == nil {
				*n = nil
			}
		},
	}
}

var gatewaySlots = []gatewaySlot{
	networkSlot("ingress.external", func(g *openchoreov1alpha1.GatewaySpec) **openchoreov1alpha1.GatewayNetworkSpec { return &g.Ingress }, false),
	networkSlot("ingress.internal", func(g *openchoreov1alpha1.GatewaySpec) **openchoreov1alpha1.GatewayNetworkSpec { return &g.Ingress }, true),
	networkSlot("egress.external", func(g *openchoreov1alpha1.GatewaySpec) **openchoreov1alpha1.GatewayNetworkSpec { return &g.Egress }, false),
	networkSlot("egress.internal", func(g *openchoreov1alpha1.GatewaySpec) **openchoreov1alpha1.GatewayNetworkSpec { return &g.Egress }, true),
}

// pointEnvironment points an environment's gateway settings at the new gateways, or back at
// the old ones. A setting the environment falls back on from its data plane is set on the
// environment, and recorded; moving back removes it again.
func (m *Migrator) pointEnvironment(ctx context.Context, key client.ObjectKey, moved, back map[string]string, revert bool) error {
	env := &openchoreov1alpha1.Environment{}
	if err := m.cp.Get(ctx, key, env); err != nil {
		return err
	}
	dp, err := controller.GetDataPlaneFromRef(ctx, m.cp, env.Namespace, env.Spec.DataPlaneRef)
	if err != nil {
		return err
	}
	dpGateway := dp.ToDataPlane().Spec.Gateway
	patch := client.MergeFrom(env.DeepCopy())
	added := overrideSet(env)
	for _, slot := range gatewaySlots {
		own := slot.get(&env.Spec.Gateway)
		inherited := slot.get(&dpGateway)
		switch {
		case !revert && own != nil && moved[own.Namespace] != "":
			own = own.DeepCopy()
			own.Namespace = moved[own.Namespace]
			slot.set(&env.Spec.Gateway, own)
		case !revert && own == nil && inherited != nil && moved[inherited.Namespace] != "":
			own = inherited.DeepCopy()
			own.Namespace = moved[own.Namespace]
			slot.set(&env.Spec.Gateway, own)
			added[slot.name] = true
		case revert && own != nil && back[own.Namespace] != "":
			restored := own.DeepCopy()
			restored.Namespace = back[own.Namespace]
			if added[slot.name] && inherited != nil && apiequality.Semantic.DeepEqual(restored, inherited) {
				slot.set(&env.Spec.Gateway, nil)
			} else {
				slot.set(&env.Spec.Gateway, restored)
			}
			delete(added, slot.name)
		}
	}
	setOverrideSet(env, added)
	m.printf("pointing environment %s at the %s gateways", objectKey(env), map[bool]string{false: "new", true: "old"}[revert])
	if err := m.cp.Patch(ctx, env, patch, client.FieldOwner(FieldManager)); err != nil {
		return fmt.Errorf("environment %s: %w", objectKey(env), err)
	}
	return nil
}

// overrideSet returns the gateway settings of an environment that gateways set from its data
// plane's.
func overrideSet(env *openchoreov1alpha1.Environment) map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Split(env.Annotations[annotationGatewayOverrides], ",") {
		if name != "" {
			out[name] = true
		}
	}
	return out
}

func setOverrideSet(env *openchoreov1alpha1.Environment, set map[string]bool) {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		delete(env.Annotations, annotationGatewayOverrides)
		return
	}
	if env.Annotations == nil {
		env.Annotations = map[string]string{}
	}
	env.Annotations[annotationGatewayOverrides] = strings.Join(names, ",")
}

// platformNamespaces returns the old namespaces of the control plane and the observability
// planes, whose gateways serve the API, the portal and the observer. relocate records the
// plane it moved on the new namespace.
func (m *Migrator) platformNamespaces(ctx context.Context) (map[string]bool, error) {
	list := &corev1.NamespaceList{}
	if err := m.cp.List(ctx, list); err != nil {
		return nil, err
	}
	out := map[string]bool{m.opts.ControlPlaneNamespace: true}
	for _, ns := range list.Items {
		from := ns.Annotations[annotationRelocatedFrom]
		if from == "" {
			continue
		}
		plane, ok := ns.Annotations[annotationRelocatedPlane]
		if !ok {
			// Relocated before the plane was recorded: go by the default namespace names.
			plane = strings.TrimPrefix(from, "openchoreo-")
		}
		if plane == planeControl || plane == planeObservability {
			out[from] = true
		}
	}
	return out, nil
}

// planeGateways returns the gateways, as NAMESPACE/NAME, that data planes and environments
// route through.
func (m *Migrator) planeGateways(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	add := func(g *openchoreov1alpha1.GatewaySpec) {
		for _, slot := range gatewaySlots {
			if ep := slot.get(g); ep != nil {
				out[ep.Namespace+"/"+ep.Name] = true
			}
		}
	}
	dps := &openchoreov1alpha1.DataPlaneList{}
	if err := m.cp.List(ctx, dps); err != nil {
		return nil, fmt.Errorf("list DataPlanes: %w", err)
	}
	for i := range dps.Items {
		add(&dps.Items[i].Spec.Gateway)
	}
	cdps := &openchoreov1alpha1.ClusterDataPlaneList{}
	if err := m.cp.List(ctx, cdps); err != nil {
		return nil, fmt.Errorf("list ClusterDataPlanes: %w", err)
	}
	for i := range cdps.Items {
		add(&cdps.Items[i].Spec.Gateway)
	}
	envs := &openchoreov1alpha1.EnvironmentList{}
	if err := m.cp.List(ctx, envs); err != nil {
		return nil, fmt.Errorf("list Environments: %w", err)
	}
	for i := range envs.Items {
		add(&envs.Items[i].Spec.Gateway)
	}
	return out, nil
}

// checkAddresses fails unless every gateway moved to is programmed with an address. Moving
// some routes while the gateways moved from serve the others needs both to serve at once:
// on a single node the new gateways get no address while the old ones hold the ports.
func (m *Migrator) checkAddresses(ctx context.Context, moves []gatewayMove) error {
	for _, mv := range moves {
		gw := &unstructured.Unstructured{}
		gw.SetGroupVersionKind(gatewayGVK)
		if err := m.cp.Get(ctx, client.ObjectKey{Namespace: mv.to, Name: mv.name}, gw); err != nil {
			return fmt.Errorf("gateway %s/%s: %w", mv.to, mv.name, err)
		}
		conditions, _, _ := unstructured.NestedSlice(gw.Object, "status", "conditions")
		addresses, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
		if !hasTrueCondition(conditions, "Programmed") || len(addresses) == 0 {
			return fmt.Errorf("gateway %s/%s has no address of its own while %s/%s serves; it needs one to take an "+
				"environment's routes alone. On a single node, where the gateways share ports, move every "+
				"environment at once with gateways", mv.to, mv.name, mv.from, mv.name)
		}
	}
	return nil
}

// gatewayMoves lists the gateways of the relocated namespaces that have a counterpart in
// the new namespace.
func (m *Migrator) gatewayMoves(ctx context.Context, moved map[string]string) ([]gatewayMove, error) {
	var moves []gatewayMove
	for from, to := range moved {
		olds, err := m.gatewayNames(ctx, from)
		if err != nil {
			return nil, err
		}
		news, err := m.gatewayNames(ctx, to)
		if err != nil {
			return nil, err
		}
		for _, name := range olds {
			if !slices.Contains(news, name) {
				m.printf("gateway %s/%s has no counterpart in %s, left alone", from, name, to)
			}
		}
		for _, name := range news {
			moves = append(moves, gatewayMove{name: name, from: from, to: to})
		}
	}
	sort.Slice(moves, func(i, j int) bool { return moves[i].from+moves[i].name < moves[j].from+moves[j].name })
	return moves, nil
}

// retireOldGateways deletes the gateways moved from and waits until the ones moved to take
// over. Each is recorded first in its namespace's openriti-migrate-gateways ConfigMap, from
// which rollback creates it again.
func (m *Migrator) retireOldGateways(ctx context.Context, moves []gatewayMove) error {
	for _, mv := range moves {
		gw := &unstructured.Unstructured{}
		gw.SetGroupVersionKind(gatewayGVK)
		err := m.cp.Get(ctx, client.ObjectKey{Namespace: mv.from, Name: mv.name}, gw)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err := m.recordGateway(ctx, gw); err != nil {
			return err
		}
		m.printf("deleting gateway %s/%s", mv.from, mv.name)
		if err := client.IgnoreNotFound(m.cp.Delete(ctx, gw)); err != nil {
			return err
		}
	}
	for _, mv := range moves {
		if err := m.waitProgrammed(ctx, mv.to, mv.name); err != nil {
			return err
		}
	}
	return nil
}

// recordGateway keeps the manifest of a gateway about to be deleted.
func (m *Migrator) recordGateway(ctx context.Context, gw *unstructured.Unstructured) error {
	kept := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gw.GetAPIVersion(), "kind": gw.GetKind(), "spec": gw.Object["spec"],
	}}
	kept.SetName(gw.GetName())
	kept.SetNamespace(gw.GetNamespace())
	kept.SetLabels(gw.GetLabels())
	annotations := gw.GetAnnotations()
	delete(annotations, annotationLastApplied)
	kept.SetAnnotations(annotations)
	data, err := json.Marshal(kept.Object)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: gw.GetNamespace(), Name: gatewaysConfigMap}}
	err = m.cp.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if apierrors.IsNotFound(err) {
		cm.Data = map[string]string{gw.GetName(): string(data)}
		return m.cp.Create(ctx, cm, client.FieldOwner(FieldManager))
	}
	if err != nil {
		return err
	}
	patch := client.MergeFrom(cm.DeepCopy())
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[gw.GetName()] = string(data)
	return m.cp.Patch(ctx, cm, patch, client.FieldOwner(FieldManager))
}

// waitRolledOut waits until every replica of a Deployment runs its current template.
func (m *Migrator) waitRolledOut(ctx context.Context, d *appsv1.Deployment) error {
	what := "deployment " + d.Namespace + "/" + d.Name + " to roll out"
	return m.wait(ctx, what, func(ctx context.Context) (bool, error) {
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
			return false, err
		}
		s := d.Status
		return s.ObservedGeneration >= d.Generation && s.UpdatedReplicas == ptr.Deref(d.Spec.Replicas, 1) &&
			s.Replicas == s.UpdatedReplicas && s.AvailableReplicas == s.UpdatedReplicas, nil
	})
}

// releaseRoutes returns the routes the RenderedReleases apply, by routeKey.
func (m *Migrator) releaseRoutes(ctx context.Context) (map[string]bool, error) {
	releases := &openchoreov1alpha1.RenderedReleaseList{}
	if err := m.cp.List(ctx, releases); err != nil {
		return nil, fmt.Errorf("list RenderedReleases: %w", err)
	}
	out := map[string]bool{}
	for i := range releases.Items {
		for _, r := range renderedRoutes(&releases.Items[i]) {
			out[routeKey(r)] = true
		}
	}
	return out, nil
}

// waitReleasesRendered waits until none of the held releases routes to a gateway moved from.
func (m *Migrator) waitReleasesRendered(ctx context.Context, held []*openchoreov1alpha1.RenderedRelease, moves []gatewayMove) error {
	var stale []string
	err := m.wait(ctx, "the releases to be rendered for the gateways moved to", func(ctx context.Context) (bool, error) {
		stale = stale[:0]
		for _, rr := range held {
			if err := m.cp.Get(ctx, client.ObjectKeyFromObject(rr), rr); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return false, err
			}
			if slices.ContainsFunc(renderedRoutes(rr), func(r *unstructured.Unstructured) bool { return namesMove(r, moves) }) {
				stale = append(stale, objectKey(rr))
			}
		}
		return len(stale) == 0, nil
	})
	if err != nil && len(stale) > 0 {
		return fmt.Errorf("%w: RenderedReleases %s still route to the gateways moved from, as their bindings failed to "+
			"render or their templates name the gateway namespace; the releases stay held, so nothing deploys "+
			"to them until they are fixed and gateways runs again", err, strings.Join(stale, ", "))
	}
	return err
}

// waitRoutesDetached waits until the RenderedRelease controller has applied the re-rendered
// routes, which name the gateways moved to only.
func (m *Migrator) waitRoutesDetached(ctx context.Context, routes []*unstructured.Unstructured, released map[string]bool,
	moves []gatewayMove) error {
	for _, r := range routes {
		if !released[routeKey(r)] {
			continue
		}
		what := fmt.Sprintf("%s %s/%s to be detached from the gateways moved from", r.GetKind(), r.GetNamespace(), r.GetName())
		if err := m.wait(ctx, what, func(ctx context.Context) (bool, error) {
			cur := &unstructured.Unstructured{}
			cur.SetGroupVersionKind(r.GroupVersionKind())
			if err := m.cp.Get(ctx, client.ObjectKeyFromObject(r), cur); err != nil {
				return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
			}
			return !namesMove(cur, moves), nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// renderedRoutes returns the routes among the resources of a release.
func renderedRoutes(rr *openchoreov1alpha1.RenderedRelease) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, res := range rr.Spec.Resources {
		if res.Object == nil {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON(res.Object.Raw); err != nil {
			continue
		}
		if isRoute(obj.GroupVersionKind()) {
			out = append(out, obj)
		}
	}
	return out
}

func isRoute(gvk schema.GroupVersionKind) bool {
	return slices.ContainsFunc(routeGVKs, func(r schema.GroupVersionKind) bool { return r.Group == gvk.Group && r.Kind == gvk.Kind })
}

func routeKey(r *unstructured.Unstructured) string {
	return r.GetKind() + "/" + r.GetNamespace() + "/" + r.GetName()
}

// namesMove reports whether a route has a parent that is a moving gateway.
func namesMove(r *unstructured.Unstructured, moves []gatewayMove) bool {
	refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
	return slices.ContainsFunc(refs, func(ref any) bool {
		rm, _ := ref.(map[string]any)
		return slices.ContainsFunc(moves, func(mv gatewayMove) bool { return mv.matches(r.GetNamespace(), rm) })
	})
}

func (m *Migrator) gatewayNames(ctx context.Context, ns string) ([]string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gatewayGVK.GroupVersion().WithKind("GatewayList"))
	if err := m.cp.List(ctx, list, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("list gateways in %s: %w", ns, err)
	}
	names := make([]string, 0, len(list.Items))
	for _, gw := range list.Items {
		names = append(names, gw.GetName())
	}
	return names, nil
}

func (mv gatewayMove) matches(routeNS string, ref map[string]any) bool {
	group, ok := ref["group"].(string)
	if !ok {
		group = gatewayGroup
	}
	kind, ok := ref["kind"].(string)
	if !ok {
		kind = gatewayKind
	}
	ns, ok := ref["namespace"].(string)
	if !ok {
		ns = routeNS
	}
	return group == gatewayGroup && kind == gatewayKind && ns == mv.from && ref["name"] == mv.name
}

// routesOf lists the routes outside the relocated namespaces that name a moving gateway.
// Routes of the old plane releases are left to be deleted with them.
func (m *Migrator) routesOf(ctx context.Context, moves []gatewayMove, moved map[string]string) ([]*unstructured.Unstructured, error) {
	skip := map[string]bool{}
	for from, to := range moved {
		skip[from], skip[to] = true, true
	}
	var out []*unstructured.Unstructured
	for _, gvk := range routeGVKs {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("list %s: %w", gvk.Kind, err)
		}
		for i := range list.Items {
			r := &list.Items[i]
			if skip[r.GetNamespace()] {
				continue
			}
			if namesMove(r, moves) {
				r.SetGroupVersionKind(gvk)
				out = append(out, r)
			}
		}
	}
	return out, nil
}

func (m *Migrator) patchParents(ctx context.Context, r *unstructured.Unstructured, refs []any) error {
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"parentRefs": refs}})
	if err != nil {
		return err
	}
	if err := m.cp.Patch(ctx, r, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
		return fmt.Errorf("%s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}
	return nil
}

// addParents attaches a route to the gateways moved to as well. With record, a route that no
// release applies keeps its parentRefs as they were, for rollback.
func (m *Migrator) addParents(ctx context.Context, r *unstructured.Unstructured, moves []gatewayMove, record bool) error {
	refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
	out := slices.Clone(refs)
	for _, ref := range refs {
		rm, _ := ref.(map[string]any)
		for _, mv := range moves {
			if !mv.matches(r.GetNamespace(), rm) {
				continue
			}
			next := runtimeDeepCopy(rm).(map[string]any)
			next["namespace"] = mv.to
			if !slices.ContainsFunc(out, func(o any) bool { return equalValues(o, next) }) {
				out = append(out, next)
			}
		}
	}
	if len(out) == len(refs) {
		return nil
	}
	m.printf("attaching %s %s/%s to the gateways moved to", r.GetKind(), r.GetNamespace(), r.GetName())
	if _, recorded := r.GetAnnotations()[annotationParentRefs]; record && !recorded {
		original, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{
			"annotations": map[string]string{annotationParentRefs: string(original)},
		}})
		if err != nil {
			return err
		}
		if err := m.cp.Patch(ctx, r, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("%s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
		}
	}
	return m.patchParents(ctx, r, out)
}

// forgetParentRefs removes the parentRefs that gateways recorded on routes for rollback, once
// the migration cannot be rolled back.
func (m *Migrator) forgetParentRefs(ctx context.Context) error {
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{annotationParentRefs: nil},
	}})
	if err != nil {
		return err
	}
	for _, gvk := range routeGVKs {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list %s: %w", gvk.Kind, err)
		}
		for i := range list.Items {
			r := &list.Items[i]
			if _, ok := r.GetAnnotations()[annotationParentRefs]; !ok || m.opts.DryRun {
				continue
			}
			if err := m.cp.Patch(ctx, r, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
				return fmt.Errorf("%s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
			}
		}
	}
	return nil
}

// dropOldParents detaches a route that no RenderedRelease applies from the deleted gateways.
func (m *Migrator) dropOldParents(ctx context.Context, r *unstructured.Unstructured, moves []gatewayMove) error {
	if err := m.cp.Get(ctx, client.ObjectKeyFromObject(r), r); err != nil {
		return client.IgnoreNotFound(err)
	}
	refs, _, _ := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
	out := slices.DeleteFunc(slices.Clone(refs), func(ref any) bool {
		rm, _ := ref.(map[string]any)
		return slices.ContainsFunc(moves, func(mv gatewayMove) bool { return mv.matches(r.GetNamespace(), rm) })
	})
	if len(out) == len(refs) {
		return nil
	}
	if release := r.GetAnnotations()[helmReleaseName]; release != "" {
		m.printf("%s %s/%s belongs to release %s/%s: set its gateway namespace in the release's values before it is upgraded",
			r.GetKind(), r.GetNamespace(), r.GetName(), r.GetAnnotations()[helmReleaseNamespace], release)
	}
	return m.patchParents(ctx, r, out)
}

func (m *Migrator) waitAccepted(ctx context.Context, r *unstructured.Unstructured, moves []gatewayMove) error {
	what := fmt.Sprintf("the new gateways to accept %s %s/%s", r.GetKind(), r.GetNamespace(), r.GetName())
	return m.wait(ctx, what, func(ctx context.Context) (bool, error) {
		cur := &unstructured.Unstructured{}
		cur.SetGroupVersionKind(r.GroupVersionKind())
		if err := m.cp.Get(ctx, client.ObjectKeyFromObject(r), cur); err != nil {
			return false, err
		}
		refs, _, _ := unstructured.NestedSlice(cur.Object, "spec", "parentRefs")
		parents, _, _ := unstructured.NestedSlice(cur.Object, "status", "parents")
		for _, ref := range refs {
			rm, _ := ref.(map[string]any)
			for _, mv := range moves {
				if !mv.matches(cur.GetNamespace(), rm) {
					continue
				}
				if !slices.ContainsFunc(parents, func(p any) bool { return parentAccepted(p, mv.to, mv.name) }) {
					return false, nil
				}
			}
		}
		return true, nil
	})
}

func parentAccepted(p any, ns, name string) bool {
	pm, _ := p.(map[string]any)
	ref, _ := pm["parentRef"].(map[string]any)
	if ref["namespace"] != ns || ref["name"] != name {
		return false
	}
	conditions, _ := pm["conditions"].([]any)
	return hasTrueCondition(conditions, "Accepted")
}

func hasTrueCondition(conditions []any, typ string) bool {
	return slices.ContainsFunc(conditions, func(c any) bool {
		cm, _ := c.(map[string]any)
		return cm["type"] == typ && cm["status"] == "True"
	})
}

func (m *Migrator) waitProgrammed(ctx context.Context, ns, name string) error {
	// Programmed can be true before the load balancer has an address, e.g. while another
	// Service still holds the ports, so an address is awaited too.
	return m.wait(ctx, "gateway "+ns+"/"+name+" to be programmed with an address", func(ctx context.Context) (bool, error) {
		gw := &unstructured.Unstructured{}
		gw.SetGroupVersionKind(gatewayGVK)
		if err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, gw); err != nil {
			return false, err
		}
		conditions, _, _ := unstructured.NestedSlice(gw.Object, "status", "conditions")
		addresses, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
		return hasTrueCondition(conditions, "Programmed") && len(addresses) > 0, nil
	})
}

func (m *Migrator) gatewayAddresses(ctx context.Context, ns, name string) string {
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	if err := m.cp.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, gw); err != nil {
		return err.Error()
	}
	addresses, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
	var out []string
	for _, a := range addresses {
		if am, ok := a.(map[string]any); ok {
			out = append(out, fmt.Sprint(am["value"]))
		}
	}
	if len(out) == 0 {
		return "no address yet"
	}
	return strings.Join(out, ", ")
}

// repointPlanes moves the gateway namespaces of the planes and environments to the relocated
// ones. The gateway settings an environment cutover gave an environment from its data plane's
// are then removed where they match the data plane's again.
func (m *Migrator) repointPlanes(ctx context.Context, moved map[string]string) error {
	for _, kind := range []string{"ClusterDataPlane", "DataPlane", "Environment"} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(openchoreov1alpha1.GroupVersion.WithKind(kind + "List"))
		if err := m.cp.List(ctx, list); err != nil {
			return fmt.Errorf("list %s: %w", kind, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			gateway, ok, _ := unstructured.NestedMap(obj.Object, "spec", "gateway")
			if !ok {
				continue
			}
			changed := false
			for _, dir := range []string{"ingress", "egress"} {
				for _, vis := range []string{"external", "internal"} {
					ns, ok, _ := unstructured.NestedString(gateway, dir, vis, "namespace")
					if to := moved[ns]; ok && to != "" {
						_ = unstructured.SetNestedField(gateway, to, dir, vis, "namespace")
						changed = true
					}
				}
			}
			if !changed {
				continue
			}
			body, err := json.Marshal(map[string]any{"spec": map[string]any{"gateway": gateway}})
			if err != nil {
				return err
			}
			m.printf("pointing %s %s at the new gateways", kind, objectKey(obj))
			if err := m.cp.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager)); err != nil {
				return fmt.Errorf("%s %s: %w", kind, objectKey(obj), err)
			}
		}
	}
	return m.dropEnvironmentOverrides(ctx)
}

// dropEnvironmentOverrides removes the gateway settings an environment cutover set on
// environments, where they match their data plane's.
func (m *Migrator) dropEnvironmentOverrides(ctx context.Context) error {
	envs := &openchoreov1alpha1.EnvironmentList{}
	if err := m.cp.List(ctx, envs); err != nil {
		return fmt.Errorf("list Environments: %w", err)
	}
	for i := range envs.Items {
		env := &envs.Items[i]
		added := overrideSet(env)
		if len(added) == 0 {
			continue
		}
		dp, err := controller.GetDataPlaneFromRef(ctx, m.cp, env.Namespace, env.Spec.DataPlaneRef)
		if err != nil {
			return fmt.Errorf("data plane of environment %s: %w", objectKey(env), err)
		}
		dpGateway := dp.ToDataPlane().Spec.Gateway
		patch := client.MergeFrom(env.DeepCopy())
		for _, slot := range gatewaySlots {
			if !added[slot.name] {
				continue
			}
			if apiequality.Semantic.DeepEqual(slot.get(&env.Spec.Gateway), slot.get(&dpGateway)) {
				slot.set(&env.Spec.Gateway, nil)
			}
			delete(added, slot.name)
		}
		setOverrideSet(env, added)
		m.printf("environment %s falls back on the gateways of its data plane again", objectKey(env))
		if err := m.cp.Patch(ctx, env, patch, client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("environment %s: %w", objectKey(env), err)
		}
	}
	return nil
}
