# Migrating from OpenChoreo to OpenRiti

OpenRiti 1.4 moves the control plane resources from the `openchoreo.dev` API group to `openriti.dev`, and every `openchoreo.dev/` label, annotation and finalizer key to `openriti.dev/`. The charts are renamed too: `openriti-control-plane`, `openriti-data-plane`, `openriti-observability-plane` and `openriti-workflow-plane`. They install into `openriti-*` namespaces, with images from `ghcr.io/openriti` and internal names such as `openriti-api`. The Go module and binary names stay as they are.

This guide moves a running OpenChoreo 1.3 installation to OpenRiti without restarting user workloads, except for one rolling restart of each pod in the hybrid phase and one more in the final step, which drops the `openchoreo.dev/` keys. The planes move to their new namespaces side by side with the old ones, which are removed at the end.

## How it works

The control plane objects are copied to the new group by `openriti-migrate`. Each copy keeps its name, spec and status, and records the UID of the object it was copied from in the `openriti.dev/legacy-uid` annotation. The OpenRiti controllers use that UID wherever OpenChoreo used the object's UID, such as the `openchoreo.dev/component-uid` labels on the planes, so the planes see the same values.

What the controllers apply to the planes depends on the label migration phase of each binding, set in the `openriti.dev/label-migration-phase` label of ReleaseBindings, EndpointReleaseBindings, ResourceReleaseBindings and ProjectReleaseBindings. The binding controllers render the RenderedReleases of a binding in its phase and copy the label to them. The RenderedRelease controller applies the objects as they are rendered:

| Phase | Selectors | Pod template and object labels | API group of alert rules | Effect of moving to it |
| --- | --- | --- | --- | --- |
| `legacy` | `openchoreo.dev/` keys | `openchoreo.dev/` keys | `openchoreo.dev` | No pod changes |
| `hybrid` | `openchoreo.dev/` keys | both keys | `openriti.dev` | Each pod rolls once |
| `new` | `openriti.dev/` keys | both keys | `openriti.dev` | Workloads are recreated around their running pods |
| `native` | `openriti.dev/` keys | `openriti.dev/` keys | `openriti.dev` | Each pod rolls once |

Copies start in `legacy`, so the OpenRiti controllers render the planes as OpenChoreo did. A binding without the label is in `new` while the planes write the `openchoreo.dev/` keys, and in `native` after. That is set by the `global.legacyLabelKeys` value of the plane charts. It is off by default, so a fresh install carries no `openchoreo.dev/` keys. `relocate` turns it on in the values it writes, so bindings created during the migration start in `new`. A Job's pod template cannot change, so the Jobs of a binding with the label keep the `openchoreo.dev/` keys there in every phase, `native` included.

`openriti-migrate promote` sets the label on bindings and leaves the RenderedReleases to their controllers. Moving from `hybrid` to `new` changes the selectors of Deployments, StatefulSets and DaemonSets, which Kubernetes does not allow. Once the binding controller has rendered a release in `new`, `promote` deletes each such workload with its dependents orphaned and applies it again from the release. Until then, applying the release fails on the selector and the RenderedRelease controller retries. The pod template is the same in both phases, so the new workload adopts the existing ReplicaSets or pods and nothing restarts.

Every phase but `native` keeps the `openchoreo.dev/` keys on plane objects, so the observability plane, network policies of projects in other phases, and plane-side tooling keep matching them. While `global.legacyLabelKeys` is on, the platform pods of the OpenRiti charts carry them too: the network policies of user namespaces admit any pod labelled `openchoreo.dev/system-component`, which lets the new gateways reach user pods. The RenderedRelease controller then labels the objects it applies with its tracking keys under both prefixes, so the first apply of the OpenRiti controller adds the `openriti.dev/` ones to the objects OpenChoreo created. The RenderedRelease controller, `occ exec` and the wire logs of the cluster agents find plane objects and pods by the `openchoreo.dev/` keys while the value is on, since every object carries those, and by the `openriti.dev/` keys after.

Objects written for OpenChoreo keep working: the API server and `occ` translate an `openchoreo.dev` apiVersion and `openchoreo.dev/` keys to their OpenRiti form, and warn that they did.

### Moving the planes

`openriti-migrate relocate` moves one plane namespace at a time. It creates the new namespace and copies into it the inputs created by hand in the old one: Secrets, ConfigMaps and ExternalSecrets that no chart, controller or cert-manager manages. Every PersistentVolumeClaim moves with its volume, so OpenSearch, Prometheus and the observer keep their data. The other releases of the namespace, such as kgateway or the observability modules, are uninstalled and installed again in the new namespace from the same chart and version, with the namespaces in their values renamed. A release of CRDs only, such as kgateway-crds, is adopted instead, so that its CRDs and every resource of them stay. Last, it writes the values of the old plane release, renamed for the OpenRiti chart, to a file to install the new chart with.

The tool drives the `helm` CLI and needs to know where each moved chart comes from. kgateway and the OpenChoreo modules are known. Pass any other as `--chart NAME=REF`.

The old gateways keep serving until `openriti-migrate gateways` cuts the routes over. It stops the new controller manager, attaches every route to the new gateway as well as the old one, and waits until the new gateways accept them. It then deletes the old gateways, waits until each new gateway has an address, and points the planes and environments at the new gateways. The controller manager starts again with `--disable-renderedrelease-controller`, so the bindings render every release for the new gateways while nothing is applied: a release applied before it is rendered again would attach its routes to the deleted gateways alone. Once no release names an old gateway, the controller manager restarts with the RenderedRelease controller, which applies the releases and so detaches their routes from the old gateways. Routes that no release applies are detached by `gateways` itself. The controllers keep the pods of a component as they are when only the gateways its routes attach to change, so the cutover restarts no user pod. On a single node, as with k3d, the new gateways take over the old ones' ports within a second or two, and new connections are refused in between. Where a new gateway gets a new load balancer address, as on clouds, run `gateways --prepare` first: both gateways then serve every route, so DNS can move to the new addresses before the second run deletes the old gateways. The controller manager stays stopped between the two runs, so nothing deploys while DNS moves.

## Before you start

- Every plane runs OpenChoreo 1.3.
- No openchoreo.dev object is being deleted. `openriti-migrate preflight` lists them.
- Build or download `openriti-migrate`: `make go.build.openriti-migrate`. `relocate` and `cleanup` run `helm` 3.14 or later.
- The commands below reach the control plane through the current kubeconfig context. Pass `--context` to choose another. A plane in another cluster needs `--plane KIND/[NAMESPACE/]NAME=[KUBECONFIG][@CONTEXT]`, for example `--plane ClusterDataPlane/default=@k3d-dp`.
- The workflow plane is not relocated yet. It keeps running in `openchoreo-workflow-plane`, but builds do not run after the control plane moves.
- Look for workloads that use the address of a platform service, such as an OpenTelemetry collector in `openchoreo-observability-plane`. `relocate` lists the workloads and bindings that name the namespace it moves. Point them at the new namespace before step 11 deletes the old one.

## Steps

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

3. Stop the writers of openchoreo.dev resources. This scales the controller manager and the API server to zero and installs the `openriti-migrate-freeze` ValidatingAdmissionPolicy, which rejects writes to openchoreo.dev resources. Workloads keep running, but nothing deploys until the OpenRiti control plane runs, and the API and the portal are unavailable until step 8 moves their routes. Run steps 5 to 8 back to back.

   ```bash
   openriti-migrate freeze
   ```

4. Copy the control plane:

   ```bash
   openriti-migrate copy
   openriti-migrate verify
   ```

   `copy` can run again. It also points the owner references of Secrets, ConfigMaps, ServiceAccounts, Roles and RoleBindings in control plane namespaces at the copies, and adds an `openriti.dev/` key next to each `openchoreo.dev/` label of the control plane namespaces.

   To go back to OpenChoreo up to here, run `openriti-migrate unfreeze`. It removes the freeze policy and scales the controller manager and the API server back up. The copies stay and do nothing until an OpenRiti control plane runs.

5. Move the control plane, then install the OpenRiti control plane chart with the values `relocate` wrote. Review them first: they are the values of the old release, renamed.

   ```bash
   openriti-migrate relocate control-plane
   helm install openriti-control-plane oci://ghcr.io/openriti/helm-charts/openriti-control-plane \
     --namespace openriti-control-plane --values openriti-control-plane-values.yaml --wait
   ```

   kgateway moves with the control plane, and every gateway proxy rolls once to reach it. The OpenRiti controllers take over the copies in the legacy phase. They reach no plane until the planes' new agents are registered in the next steps.

6. Move each data plane, install its chart, and trust its new agent. `register` writes the agent's CA into the copied plane resource and scales the old agent down:

   ```bash
   openriti-migrate relocate data-plane
   helm install openriti-data-plane oci://ghcr.io/openriti/helm-charts/openriti-data-plane \
     --namespace openriti-data-plane --values openriti-data-plane-values.yaml --wait
   openriti-migrate register ClusterDataPlane/default --agent-namespace openriti-data-plane
   openriti-migrate verify
   ```

   `relocate` turns the NodePort Services of the old namespace into ClusterIP ones, so that the new chart can take the same node ports. The type they had is recorded in their `openriti.dev/migrate-service-type` annotation. On a single node, the new gateway gets an address only in step 8, once the old one frees its ports.

   The controllers now apply to the data plane what is already there, so no user pod restarts and every binding stays `Ready`.

7. Move each observability plane the same way. `relocate` stops the old plane's workloads first, so log and metric ingestion pauses while the modules move. Fluent Bit resumes from its position on each node. The observer's external URL routes to the stopped old observer until step 8.

   ```bash
   openriti-migrate relocate observability-plane
   helm install openriti-observability-plane oci://ghcr.io/openriti/helm-charts/openriti-observability-plane \
     --namespace openriti-observability-plane --values openriti-observability-plane-values.yaml --wait
   openriti-migrate register ClusterObservabilityPlane/default --agent-namespace openriti-observability-plane
   ```

8. Cut the routes over to the new gateways:

   ```bash
   openriti-migrate gateways
   ```

   A route that a Helm release manages, such as the identity provider's, is detached from the old gateway too, and `gateways` names its release: set the gateway namespace in that release's values before its next upgrade.

   If a release still names an old gateway after its binding renders it again, `gateways` stops with the RenderedRelease controller turned off and names the release. Either the binding failed to render, or a ComponentType or Trait template hardcodes the gateway namespace. Nothing deploys in that state: fix the binding or template and run `gateways` again. Removing `--disable-renderedrelease-controller` from the `controller-manager` Deployment by hand turns the controller back on, but it then attaches the routes of those releases to the deleted gateway alone.

   Up to this step, you can go back to OpenChoreo: delete the `openriti-*` namespaces, scale the old workloads back to the replicas recorded in their `openriti.dev/migrate-replicas` annotation, and run `openriti-migrate unfreeze`.

9. Move bindings to the hybrid phase. Each pod rolls once. Move one environment or project at a time if you like:

   ```bash
   openriti-migrate promote --phase hybrid --environment development --wait
   openriti-migrate promote --phase hybrid --wait
   ```

   Like any rollout, a component without a readiness probe, or with a single replica, can drop a few requests while its pods are replaced. Add a readiness probe or scale such components up first if that matters.

   The alert rules move to the openriti.dev group in this phase. The openriti.dev rule takes over the backend alert of the openchoreo.dev rule, which stays `Terminating` until step 11 so that nothing deletes the backend alert.

10. Move bindings to the new phase. Workloads are recreated around their running pods:

    ```bash
    openriti-migrate promote --phase new --wait
    ```

    A binding moves to `new` only once its releases settled in `hybrid`. `promote` checks that. After a recreate, `promote` removes the ReplicaSets and ControllerRevisions the old workload kept that the new selector no longer selects and that run no pods.

11. Remove the openchoreo.dev objects and CRDs, then the old releases and namespaces:

    ```bash
    openriti-migrate cleanup --planes --releases
    ```

    The old chart's admission webhooks for openchoreo.dev objects are removed first, as they reject every change once the old controller manager is stopped. The objects' finalizers are removed next and they are deleted with their dependents orphaned, so nothing acts on their deletion. `--planes` also removes the openchoreo.dev alert rules and their CRD from the observability planes, once no binding is in the legacy phase. `--releases` uninstalls the releases left in the relocated namespaces and deletes those namespaces. The old control plane namespace stays while an agent outside the relocated namespaces, such as the workflow plane's, still connects to it.

12. Drop the `openchoreo.dev/` keys. Do this once nothing reads them any more, such as observability modules, dashboards and alerts that query them. Logs and metrics stored before this step keep the old keys. Set `global.legacyLabelKeys` to `false` in the values files of the control plane, data plane and observability plane releases, and upgrade each:

    ```bash
    helm upgrade openriti-control-plane oci://ghcr.io/openriti/helm-charts/openriti-control-plane \
      --version <version> -n openriti-control-plane --values <control plane values file>
    ```

    The platform pods roll once. Then move every binding to the native phase. Each user pod rolls once more:

    ```bash
    openriti-migrate promote --phase native --wait
    ```

    `promote --phase native` refuses to run while the controller manager still writes the `openchoreo.dev/` keys, and the other phases refuse after. Secrets that External Secrets created keep the `openchoreo.dev/` labels they had, as External Secrets adds labels to a Secret but never removes them. Bindings created during the migration without the label render in `native` as soon as the controller manager restarts. A Job such a binding created before then fails to apply until `promote` labels the binding.

Every command takes `--dry-run`.

## After the migration

- Manifests, GitOps repositories, scripts and CI that write `openchoreo.dev` resources keep working through the API server and `occ`, with a warning. `kubectl apply` goes to the Kubernetes API directly, so move those manifests to `openriti.dev/v1alpha1` and `openriti.dev/` keys.
- ComponentTypes and Traits that set `openchoreo.dev/` keys keep working: the controllers render those keys by phase as they do their own.
- Platform pods carry the `openriti.dev/plane` and `openriti.dev/plane-id` labels, next to the `openchoreo.dev/` ones until step 12.
- Scripts and dashboards that name the `openchoreo-*` namespaces or the `openchoreo-api` service move to the `openriti-*` namespaces and `openriti-api`. External hostnames, such as those of the portal and the API, do not change.
