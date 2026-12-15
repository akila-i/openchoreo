# Migrating from OpenChoreo to OpenRiti

OpenRiti 1.4 moves the control plane resources from the `openchoreo.dev` API group to `openriti.dev`, and every `openchoreo.dev/` label, annotation and finalizer key to `openriti.dev/`. The charts are renamed too: `openriti-control-plane`, `openriti-data-plane`, `openriti-observability-plane` and `openriti-workflow-plane`. They install into `openriti-*` namespaces, with images from `ghcr.io/openriti` and internal names such as `openriti-api`. The Go module and binary names stay as they are.

This guide moves a running OpenChoreo 1.3 installation to OpenRiti without restarting user workloads, except for one rolling restart of each pod in the hybrid phase and one more in the final step, which drops the `openchoreo.dev/` keys. It has three parts:

1. **Switch the control plane**, once for the whole installation. OpenRiti takes over, but renders the planes as OpenChoreo did, so no pod changes. `openriti-migrate rollback` goes back to OpenChoreo.
2. **Roll the change out to the workloads**: their labels and selectors. Try it on one component, project or environment first. Every step can be undone for the same scope.
3. **Finish**: remove the openchoreo.dev objects and drop the `openchoreo.dev/` keys. There is no way back after it.

The gateways stay where OpenChoreo created them, in the `openchoreo-*` namespaces, so no address, DNS record or route changes. A later release moves them.

## How it works

The control plane objects are copied to the new group by `openriti-migrate`. Each copy keeps its name, spec and status, and records the UID of the object it was copied from in the `openriti.dev/legacy-uid` annotation. The OpenRiti controllers use that UID wherever OpenChoreo used the object's UID, such as the `openchoreo.dev/component-uid` labels on the planes, so the planes see the same values.

What the controllers apply to the planes depends on the label migration phase of each binding, set in the `openriti.dev/label-migration-phase` label of ReleaseBindings, EndpointReleaseBindings, ResourceReleaseBindings and ProjectReleaseBindings. The binding controllers render the RenderedReleases of a binding in its phase and copy the label to them. The RenderedRelease controller applies the objects as they are rendered:

| Phase | Selectors | Pod template and object labels | API group of alert rules | Effect of moving to it |
| --- | --- | --- | --- | --- |
| `legacy` | `openchoreo.dev/` keys | `openchoreo.dev/` keys | `openchoreo.dev` | No pod changes |
| `hybrid` | `openchoreo.dev/` keys | both keys | `openriti.dev` | Each pod rolls once |
| `new` | `openriti.dev/` keys | both keys | `openriti.dev` | Workloads are recreated around their running pods |
| `native` | `openriti.dev/` keys | `openriti.dev/` keys | `openriti.dev` | Each pod rolls once |

Copies start in `legacy`, so the OpenRiti controllers render the planes as OpenChoreo did. A binding moves one phase at a time, back as well as forward. A binding without the label is in `new` while the planes write the `openchoreo.dev/` keys, and in `native` after. That is set by the `global.legacyLabelKeys` value of the plane charts. It is off by default, so a fresh install carries no `openchoreo.dev/` keys. `relocate` turns it on in the values it writes, so bindings created during the migration start in `new`. A Job's pod template cannot change, so the Jobs of a binding with the label keep the `openchoreo.dev/` keys there in every phase, `native` included.

`openriti-migrate promote` sets the label on bindings and leaves the RenderedReleases to their controllers. Moving between `hybrid` and `new` changes the selectors of Deployments, StatefulSets and DaemonSets, which Kubernetes does not allow. Once the binding controller has rendered a release in the phase, `promote` deletes each such workload with its dependents orphaned and applies it again from the release. It holds the release from before it labels the binding until then, so the RenderedRelease controller applies nothing in between. The pod template is the same in both phases, so the new workload adopts the existing ReplicaSets or pods and nothing restarts.

Every phase but `native` keeps the `openchoreo.dev/` keys on plane objects, so the observability plane, network policies of projects in other phases, and plane-side tooling keep matching them. While `global.legacyLabelKeys` is on, the platform pods of the OpenRiti charts carry them too: the network policies of user namespaces admit any pod labelled `openchoreo.dev/system-component`, which lets the new gateways reach user pods. The RenderedRelease controller then labels the objects it applies with its tracking keys under both prefixes, so the first apply of the OpenRiti controller adds the `openriti.dev/` ones to the objects OpenChoreo created. The RenderedRelease controller, `occ exec` and the wire logs of the cluster agents find plane objects and pods by the `openchoreo.dev/` keys while the value is on, since every object carries those, and by the `openriti.dev/` keys after.

Objects written for OpenChoreo keep working: the API server and `occ` translate an `openchoreo.dev` apiVersion and `openchoreo.dev/` keys to their OpenRiti form, and warn that they did.

### Holding releases

While `openriti-migrate` changes what a RenderedRelease applies, it holds the release with the `openriti.dev/migrate-hold` annotation. The RenderedRelease controller applies nothing to a held release's plane and removes nothing from it, though its binding keeps rendering it. Lifting the hold applies the release at once. The annotation's value names the command that holds it, and a command that stops partway finishes the releases it holds when it runs again.

`promote` holds a release whose workloads it recreates, from before it labels the binding until it has recreated them from the release as rendered in the new phase, so that the controller does not create them first with its own replica count.

### Moving the planes

`openriti-migrate relocate` moves one plane namespace at a time. It creates the new namespace and copies into it the inputs created by hand in the old one: Secrets, ConfigMaps and ExternalSecrets that no chart, controller or cert-manager manages. Every PersistentVolumeClaim moves with its volume, so OpenSearch, Prometheus and the observer keep their data. The other releases of the namespace, such as kgateway or the observability modules, are uninstalled and installed again in the new namespace from the same chart and version, with the namespaces in their values renamed. A release of CRDs only, such as kgateway-crds, is adopted instead, so that its CRDs and every resource of them stay. Last, it writes the values of the old plane release, renamed for the OpenRiti chart, to a file to install the new chart with.

`relocate` records what it changes, for `rollback`: each volume's original claim in its `openriti.dev/migrate-original-claim` annotation, the releases it moved out, with their original values, in the old namespace's `openriti-migrate-rollback` ConfigMap, the type and node ports of each Service it turned into a ClusterIP one in the Service's `openriti.dev/migrate-service` annotation, and the parents of each route it detached in the route's `openriti.dev/migrate-parent-refs` annotation.

The tool drives the `helm` CLI and needs to know where each moved chart comes from. kgateway and the OpenChoreo modules are known. Pass any other as `--chart NAME=REF`.

### The gateways stay

The gateways stay in the old plane namespaces, with the OpenChoreo releases that created and manage them, and keep their addresses: no DNS record or route of a workload changes. A later release moves them.

`relocate` writes values that turn off the OpenRiti chart's own gateway, with `gateway.enabled: false`, and attach the chart's routes, such as those of the API, the portal and the observer, to the old gateway, with `gateway.parentRef`. The routes the old plane release created for the same hostnames are detached from the old gateway first, since Gateway API gives a conflict to the older route. kgateway moves with the control plane and keeps programming the old gateways.

The network policies of user namespaces admit the gateways' pods by their `system-component` label. The OpenChoreo charts label them `openchoreo.dev/system-component` only, which the `native` phase no longer admits, so `relocate` adds the `openriti.dev/` key of each `openchoreo.dev/` key of a gateway's `spec.infrastructure.labels`, and the gateway's pods roll once. `promote --phase native` refuses to run while a gateway the data planes or environments name lacks it.

## Before you start

- Every plane runs OpenChoreo 1.3.
- No openchoreo.dev object is being deleted. `openriti-migrate preflight` lists them.
- Build or download `openriti-migrate`: `make go.build.openriti-migrate`. `relocate`, `cleanup` and `rollback` run `helm` 3.14 or later.
- The commands below reach the control plane through the current kubeconfig context. Pass `--context` to choose another. `relocate`, `register` and `rollback` work on planes in the control plane's cluster only.
- The workflow plane is not relocated yet. It keeps running in `openchoreo-workflow-plane`, but builds do not run after the control plane moves.
- Look for workloads that use the address of a platform service, such as an OpenTelemetry collector in `openchoreo-observability-plane`. `relocate` lists the workloads and bindings that name the namespace it moves. Point them at the new namespace: the old services stop once the plane moves, though the old namespace stays while it holds gateways.

Every command takes `--dry-run`.

## Part 1: switch the control plane

1. Apply the CRDs of the OpenRiti control plane chart next to the OpenChoreo ones, as for an upgrade:

   ```bash
   helm pull oci://ghcr.io/openriti/helm-charts/openriti-control-plane \
     --version <version> --untar --untardir ./charts
   kubectl apply --server-side --force-conflicts \
     -f ./charts/openriti-control-plane/crds/
   ```

   `copy` needs them before the chart can be installed. When step 5 installs the chart, Helm finds them in place and leaves them as they are. The observability plane chart installs its CRD itself in step 7, so a cluster with only an observability plane needs nothing here.

2. Check what will be copied:

   ```bash
   openriti-migrate preflight
   ```

3. Stop the writers of openchoreo.dev resources. This scales the controller manager and the API server to zero and installs the `openriti-migrate-freeze` ValidatingAdmissionPolicy, which rejects writes to openchoreo.dev resources. Workloads keep running, but nothing deploys, and the API and the portal are unavailable, until step 5 installs the OpenRiti control plane chart. Run steps 3 to 5 back to back.

   ```bash
   openriti-migrate freeze
   ```

4. Copy the control plane:

   ```bash
   openriti-migrate copy
   openriti-migrate verify
   ```

   `copy` can run again. It also points the owner references of Secrets, ConfigMaps, ServiceAccounts, Roles and RoleBindings in control plane namespaces at the copies, and adds an `openriti.dev/` key next to each `openchoreo.dev/` label of the control plane namespaces.

5. Move the control plane, then install the OpenRiti control plane chart with the values `relocate` wrote. Review them first: they are the values of the old release, renamed.

   ```bash
   openriti-migrate relocate control-plane
   helm install openriti-control-plane oci://ghcr.io/openriti/helm-charts/openriti-control-plane \
     --namespace openriti-control-plane --values openriti-control-plane-values.yaml --wait
   ```

   kgateway moves with the control plane, and every gateway proxy rolls once to reach it. The chart creates no gateway: its routes attach to the old one in `openchoreo-control-plane`, so the API and the portal serve again at the same hostnames once it is installed. The OpenRiti controllers take over the copies in the legacy phase. They reach no plane until the planes' new agents are registered in the next steps.

6. Move each data plane, install its chart, and trust its new agent. `register` writes the agent's CA into the copied plane resource and scales the old agent down:

   ```bash
   openriti-migrate relocate data-plane
   helm install openriti-data-plane oci://ghcr.io/openriti/helm-charts/openriti-data-plane \
     --namespace openriti-data-plane --values openriti-data-plane-values.yaml --wait
   openriti-migrate register ClusterDataPlane/default --agent-namespace openriti-data-plane
   openriti-migrate verify
   ```

   `relocate` turns the NodePort Services of the old namespace into ClusterIP ones, so that the new chart can take the same node ports. The data plane's gateway stays in `openchoreo-data-plane`, and the data planes and environments go on naming it.

   The controllers now apply to the data plane what is already there, so no user pod restarts and every binding stays `Ready`.

7. Move each observability plane the same way. `relocate` stops the old plane's workloads first, so log and metric ingestion pauses while the modules move. Fluent Bit resumes from its position on each node. The observer's external URL serves again once the chart is installed, through the old gateway.

   ```bash
   openriti-migrate relocate observability-plane
   helm install openriti-observability-plane oci://ghcr.io/openriti/helm-charts/openriti-observability-plane \
     --namespace openriti-observability-plane --values openriti-observability-plane-values.yaml --wait
   openriti-migrate register ClusterObservabilityPlane/default --agent-namespace openriti-observability-plane
   ```

The OpenRiti API, portal and observer now serve, at the same hostnames and through the same gateways, and deployments go through OpenRiti. Every pod still runs as OpenChoreo applied it; the OpenRiti controller only added its tracking labels, under the `openriti.dev/` keys, to the objects OpenChoreo created.

### Going back to OpenChoreo

Until part 3, `rollback` goes back to OpenChoreo, as long as every binding is in the legacy phase with its releases applied there. Move them back first with `promote --phase legacy --wait`.

```bash
openriti-migrate rollback --dry-run
openriti-migrate rollback
```

`rollback` stops the OpenRiti control plane and moves each relocated namespace back, the control plane last: it uninstalls the releases of the new namespace, carries the volumes back to their original claims, installs the releases `relocate` moved out from the same chart, version and values, restores the node ports and scales the stopped workloads back up. It then attaches the routes `relocate` detached to their gateways again, points the owner references `copy` moved back at the openchoreo.dev objects, removes the openriti.dev copies, and unfreezes the OpenChoreo control plane. The openriti.dev CRDs stay installed and hold nothing, and the gateways keep the `openriti.dev/` labels `relocate` added, which OpenChoreo ignores.

Changes made through OpenRiti since the switch are lost: OpenChoreo goes on from its objects as they were, and `rollback` lists the copies that changed. Objects created through OpenRiti have no OpenChoreo counterpart, so `rollback` stops on them; delete them, or pass `--force` to delete them with the rollback. It also stops on a release whose objects on the plane are not as it renders them in the legacy phase, such as one still moving back; `--force` leaves those for OpenChoreo to apply again. The objects the OpenRiti chart created itself, such as its default roles, are deleted without asking.

Before step 5, `openriti-migrate unfreeze` is enough: it removes the freeze policy and scales the controller manager and the API server back up. The copies stay and do nothing.

## Part 2: roll out to the workloads

Each step takes `--namespace`, `--project`, `--environment` and `--component` (ReleaseBindings only) to try it on a part of the installation first. Without them it moves everything. `verify` takes the same flags and reports how the selected bindings' releases settled.

1. Move bindings to the hybrid phase. Each pod rolls once:

   ```bash
   openriti-migrate promote --phase hybrid --component api --wait
   openriti-migrate verify --component api
   openriti-migrate promote --phase hybrid --environment development --wait
   openriti-migrate promote --phase hybrid --wait
   ```

   Like any rollout, a component without a readiness probe, or with a single replica, can drop a few requests while its pods are replaced. Add a readiness probe or scale such components up first if that matters.

   The alert rules move to the openriti.dev group in this phase. The openriti.dev rule takes over the backend alert of the openchoreo.dev rule, which stays `Terminating` until `cleanup` so that nothing deletes the backend alert. Once the observability plane moved, only openriti.dev rules are synced to the backend: until a binding leaves the legacy phase, changes to its alert rules wait.

2. Move bindings to the new phase. Workloads are recreated around their running pods:

   ```bash
   openriti-migrate promote --phase new --component api --wait
   openriti-migrate promote --phase new --wait
   ```

   A binding moves to or from `new` only once its releases settled in the phase it leaves. `promote` checks that. After a recreate, `promote` removes the ReplicaSets and ControllerRevisions the old workload kept that the new selector no longer selects and that run no pods. An autoscaler's replica count is kept.

To undo a step for the same scope:

```bash
openriti-migrate promote --phase hybrid --component api --wait   # from new
openriti-migrate promote --phase legacy --component api --wait   # from hybrid
```

Moving back to `legacy` hands the backend alerts back to the openchoreo.dev rules: the openriti.dev rules are removed without deleting the backend alerts, which are then synced again only after a rollback to OpenChoreo, or once the binding leaves the legacy phase again.

## Part 3: finish

There is no way back to OpenChoreo after this part.

1. Remove the openchoreo.dev objects and CRDs, then the old releases and namespaces that hold no gateways:

   ```bash
   openriti-migrate cleanup --planes --releases
   ```

   The old chart's admission webhooks for openchoreo.dev objects are removed first, as they reject every change once the old controller manager is stopped. The objects' finalizers are removed next and they are deleted with their dependents orphaned, so nothing acts on their deletion. `--planes` also removes the openchoreo.dev alert rules and their CRD from the observability planes, once no binding is in the legacy phase. `--releases` uninstalls the releases left in the relocated namespaces and deletes those namespaces, except the namespaces that hold gateways, which stay with the OpenChoreo releases that manage them. The old control plane namespace also stays while an agent outside the relocated namespaces, such as the workflow plane's, still connects to it. What `relocate` recorded for `rollback` is removed.

   `cleanup --planes` with a scope removes only the leftover openchoreo.dev alert rules of the selected bindings that left the legacy phase, and can run during part 2.

2. Drop the `openchoreo.dev/` keys. Do this once nothing reads them any more, such as observability modules, dashboards and alerts that query them. Logs and metrics stored before this step keep the old keys. Set `global.legacyLabelKeys` to `false` in the values files of the control plane, data plane and observability plane releases, and upgrade each:

   ```bash
   helm upgrade openriti-control-plane oci://ghcr.io/openriti/helm-charts/openriti-control-plane \
     --version <version> -n openriti-control-plane --values <control plane values file>
   ```

   The platform pods roll once. Then move every binding to the native phase. Each user pod rolls once more:

   ```bash
   openriti-migrate promote --phase native --wait
   ```

   `promote --phase native` refuses to run while the controller manager still writes the `openchoreo.dev/` keys, or while a gateway the data planes or environments name labels its pods with `openchoreo.dev/system-component` only, and the other phases refuse after. Secrets that External Secrets created keep the `openchoreo.dev/` labels they had, as External Secrets adds labels to a Secret but never removes them. Bindings created during the migration without the label render in `native` as soon as the controller manager restarts. A Job such a binding created before then fails to apply until `promote` labels the binding.

## After the migration

- Manifests, GitOps repositories, scripts and CI that write `openchoreo.dev` resources keep working through the API server and `occ`, with a warning. `kubectl apply` goes to the Kubernetes API directly, so move those manifests to `openriti.dev/v1alpha1` and `openriti.dev/` keys.
- ComponentTypes and Traits that set `openchoreo.dev/` keys keep working: the controllers render those keys by phase as they do their own.
- Platform pods carry the `openriti.dev/plane` and `openriti.dev/plane-id` labels, next to the `openchoreo.dev/` ones until the last step of part 3.
- The gateways stay in the `openchoreo-*` namespaces, managed by the OpenChoreo releases there, until a later release moves them. Leave those releases installed and do not upgrade them: change a gateway's listeners or certificates on the Gateway itself. The OpenRiti charts route through them with `gateway.parentRef`.
- Scripts and dashboards that name the `openchoreo-*` namespaces or the `openchoreo-api` service move to the `openriti-*` namespaces and `openriti-api`. External hostnames, such as those of the portal and the API, do not change.
