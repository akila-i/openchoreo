# Migrating from OpenChoreo to OpenRiti

OpenRiti 1.4 moves the control plane resources from the `openchoreo.dev` API group to `openriti.dev`, and every `openchoreo.dev/` label, annotation and finalizer key to `openriti.dev/`. Chart names, namespaces, images, the Go module and binary names stay as they are. This guide moves a running OpenChoreo 1.3 installation to OpenRiti without restarting user workloads, except for one rolling restart of each pod in the hybrid phase.

## How it works

The control plane objects are copied to the new group by `openriti-migrate`. Each copy keeps its name, spec and status, and records the UID of the object it was copied from in the `openriti.dev/legacy-uid` annotation. The OpenRiti controllers use that UID wherever OpenChoreo used the object's UID, such as the `openchoreo.dev/component-uid` labels on the planes, so the planes see the same values.

What the controllers apply to the planes depends on the label migration phase of each binding, set in the `openriti.dev/label-migration-phase` label of ReleaseBindings, EndpointReleaseBindings, ResourceReleaseBindings and ProjectReleaseBindings, and copied to their RenderedReleases:

| Phase | Selectors | Pod template and object labels | API group of alert rules | Effect of moving to it |
| --- | --- | --- | --- | --- |
| `legacy` | `openchoreo.dev/` keys | `openchoreo.dev/` keys | `openchoreo.dev` | Nothing changes on the planes |
| `hybrid` | `openchoreo.dev/` keys | both keys | `openriti.dev` | Each pod rolls once |
| `new` | `openriti.dev/` keys | both keys | `openriti.dev` | Workloads are recreated around their running pods |

Copies start in `legacy`, so the OpenRiti controllers render the planes as OpenChoreo did. A binding without the label is in `new`: bindings created after the migration start there.

Moving from `hybrid` to `new` changes the selectors of Deployments, StatefulSets and DaemonSets, which Kubernetes does not allow. `openriti-migrate promote` deletes each such workload with its dependents orphaned and applies it again with the new selector. The pod template is the same in both phases, so the new workload adopts the existing ReplicaSets or pods and nothing restarts.

Every phase keeps the `openchoreo.dev/` keys on plane objects, so the observability plane, network policies of projects in other phases, and plane-side tooling keep matching them.

Objects written for OpenChoreo keep working: the API server and `occ` translate an `openchoreo.dev` apiVersion and `openchoreo.dev/` keys to their OpenRiti form, and warn that they did.

## Before you start

- Every plane runs OpenChoreo 1.3.
- No openchoreo.dev object is being deleted. `openriti-migrate preflight` lists them.
- Build or download `openriti-migrate`: `make go.build.openriti-migrate`.
- The commands below reach the control plane through the current kubeconfig context. Pass `--context` to choose another. A plane in another cluster needs `--plane KIND/[NAMESPACE/]NAME=[KUBECONFIG][@CONTEXT]`, for example `--plane ClusterDataPlane/default=@k3d-dp`.

## Steps

1. Install the OpenRiti CRDs next to the OpenChoreo ones. Helm does not upgrade CRDs, so apply them from the 1.4 charts:

   ```bash
   kubectl apply --server-side -f install/helm/openchoreo-control-plane/crds/
   kubectl apply --server-side -f install/helm/openchoreo-observability-plane/crds/
   ```

   The second command goes to each observability plane cluster.

2. Check what will be copied:

   ```bash
   openriti-migrate preflight
   ```

3. Stop the writers of openchoreo.dev resources. This scales the controller manager and the API server to zero and installs the `openriti-migrate-freeze` ValidatingAdmissionPolicy, which rejects writes to openchoreo.dev resources. Workloads keep running, but nothing deploys until the control plane is upgraded.

   ```bash
   openriti-migrate freeze
   ```

4. Copy the control plane:

   ```bash
   openriti-migrate copy
   openriti-migrate verify
   ```

   `copy` can run again. It also points the owner references of Secrets, ConfigMaps, ServiceAccounts, Roles and RoleBindings in control plane namespaces at the copies, and adds an `openriti.dev/` key next to each `openchoreo.dev/` label of the control plane namespaces.

   To go back to OpenChoreo up to here, run `openriti-migrate unfreeze`. It removes the freeze policy and scales the controller manager and the API server back up. The copies stay and do nothing until a 1.4 control plane runs.

5. Upgrade the control plane chart to 1.4, then the data, observability and workflow plane charts. The OpenRiti controllers take over the copies in the legacy phase and apply to the planes what is already there, so no user pod restarts. Every binding stays `Ready`:

   ```bash
   openriti-migrate verify
   ```

   The data plane upgrade rolls the gateway pods once to add the `openriti.dev/` labels, which the network policies of the new phase select. Upgrade every data plane before step 7.

   The freeze policy stays until step 8, so writes that go straight to openchoreo.dev objects, such as `kubectl apply` of old manifests, are rejected until then. Writes through the API server and `occ` go to the copies.

6. Move bindings to the hybrid phase. Each pod rolls once. Move one environment or project at a time if you like:

   ```bash
   openriti-migrate promote --phase hybrid --environment development --wait
   openriti-migrate promote --phase hybrid --wait
   ```

   Like any rollout, a component with a single replica can drop a few requests while its pod is replaced. Scale such components up first if that matters.

   Bindings with alert rules need an observability plane upgraded to 1.4 first: the alert rules move to the openriti.dev group in this phase. The openriti.dev rule takes over the backend alert of the openchoreo.dev rule, which stays `Terminating` until step 8 so that nothing deletes the backend alert.

7. Move bindings to the new phase. Workloads are recreated around their running pods:

   ```bash
   openriti-migrate promote --phase new --wait
   ```

   A binding moves to `new` only once its releases settled in `hybrid`. `promote` checks that. After a recreate, `promote` removes the ReplicaSets and ControllerRevisions the old workload kept that the new selector no longer selects and that run no pods.

8. Remove the openchoreo.dev objects and CRDs. Their finalizers are removed first and they are deleted with their dependents orphaned, so nothing acts on their deletion:

   ```bash
   openriti-migrate cleanup --planes
   ```

   `--planes` also removes the openchoreo.dev alert rules and their CRD from the observability planes, once no binding is in the legacy phase.

Every command takes `--dry-run`.

## After the migration

- Manifests, GitOps repositories, scripts and CI that write `openchoreo.dev` resources keep working through the API server and `occ`, with a warning. `kubectl apply` goes to the Kubernetes API directly, so move those manifests to `openriti.dev/v1alpha1` and `openriti.dev/` keys.
- ComponentTypes and Traits that set `openchoreo.dev/` keys keep working: the controllers render those keys by phase as they do their own.
- Platform pods carry the `openriti.dev/plane` and `openriti.dev/plane-id` labels next to the `openchoreo.dev/` ones.
