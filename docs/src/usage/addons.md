# Workload Addons

This provider supports a tested addon flow for unmanaged STACKIT workload
clusters:

- `cloud-provider-stackit` (the Cloud Controller Manager or CCM) runs in the workload
  cluster to manage node lifecycles, provider IDs, and STACKIT Service Load Balancers.
- A CNI (such as Cilium or Calico) is installed after the workload API server is reachable.
- The default tested CNI path uses Cilium with preconfigured values in
  `templates/addons/cilium-values.yaml`.

This split is intentional:
1. The cloud provider must run early so Kubernetes Nodes get STACKIT provider IDs
   and the external cloud-provider taint (`node.cloudprovider.kubernetes.io/uninitialized`)
   is cleared.
2. The CNI is a cluster operator choice because routing, network policy, MTU,
   IPAM, and upgrade strategy are environment-specific.

## Cloud Controller Manager (`cloud-provider-stackit`)

The STACKIT Cloud Controller Manager runs inside the workload cluster in the `kube-system` namespace.
Its manifest is defined in `templates/addons/cloud-provider-stackit.yaml` and sets up:

- ServiceAccount, RBAC roles, and ClusterRoleBindings for `stackit-cloud-controller-manager`
- `stackit-cloud-config` ConfigMap containing `cloud.yaml` with the STACKIT project ID, region, and load balancer network ID
- `stackit-cloud-secret` Secret containing the service account JSON key (`sa_key.json`)
- Deployment running `stackit-cloud-controller-manager` with controllers:
  - `cloud-node-controller`: initializes Node objects and sets `spec.providerID` to `stackit://<server-id>`
  - `cloud-node-lifecycle-controller`: cleans up Node objects when servers are deleted in STACKIT
  - `service-lb-controller`: provisions and configures STACKIT Network Load Balancers for Kubernetes `Service` objects with `type: LoadBalancer`

### Configuration Variables

The manifest `templates/addons/cloud-provider-stackit.yaml` expects these environment variables:

| Variable | Description |
| --- | --- |
| `STACKIT_PROJECT_ID` | Target STACKIT project UUID |
| `STACKIT_REGION` | Target STACKIT region (e.g. `eu01`) |
| `STACKIT_NETWORK_ID` | STACKIT network UUID for Service load balancers |
| `STACKIT_SERVICE_ACCOUNT_JSON_B64` | Base64-encoded STACKIT service account JSON key |
| `STACKIT_CLOUD_CONTROLLER_MANAGER_IMAGE` | CCM image matching the workload Kubernetes minor version (e.g. `ghcr.io/stackitcloud/cloud-provider-stackit/cloud-controller-manager:v1.35.7`) |
| `CLUSTER_NAME` | Name of the workload cluster |

Set your credentials and CCM image:

```sh
export STACKIT_SERVICE_ACCOUNT_JSON_FILE=./.stackit/cluster-api-provider-stackit-serviceaccount.json
export STACKIT_SERVICE_ACCOUNT_JSON_B64="$(base64 < "${STACKIT_SERVICE_ACCOUNT_JSON_FILE}" | tr -d '\n')"
export STACKIT_CLOUD_CONTROLLER_MANAGER_IMAGE="ghcr.io/stackitcloud/cloud-provider-stackit/cloud-controller-manager:v1.35.7"
```

> **Important:** The `cloud-provider-stackit` image minor version must match the Kubernetes minor version of the workload cluster (e.g. v1.35.x CCM for v1.35.x Kubernetes). Use `hack/validate-stackit-versions.sh` before deployment to verify compatibility.

---

## Deploying CCM with BYO Networks

When using `templates/cluster-template.yaml` or `templates/cluster-template-topology.yaml`, you provide `STACKIT_NETWORK_ID` up front. The cluster template generates:

1. A Cluster API `ClusterResourceSet` named `${CLUSTER_NAME}-cloud-provider-stackit-scoped`
2. A companion `Secret` named `${CLUSTER_NAME}-cloud-provider-stackit` containing the pre-rendered `cloud-provider-stackit.yaml`

As soon as the workload cluster API server is reachable, Cluster API automatically applies the CCM manifest into the workload cluster. No manual intervention is needed.

The resource set selects a Cluster only if its `cluster.x-k8s.io/cluster-name`
label matches the Cluster name used to render the resource set and its
`cluster-api-provider-stackit/cloud-provider-stackit` label is set to `"scoped"`.
For an existing Cluster, follow the [migration steps](#migrate-legacy-ccm-resource-sets).
Do not apply an updated template to it first. That changes its CCM label while
the legacy resource set still exists.

---

## Managed Networks and `cloud-provider-stackit`

When deploying a cluster with a managed network using `templates/cluster-template-managed-network.yaml`, `spec.network.id` is omitted. CAPSTK creates a dedicated `/24` network in STACKIT during cluster reconciliation.

Because the network ID does not exist when `clusterctl generate` is executed, the template creates the `ClusterResourceSet` but **does not include the Secret**. The STACKIT CCM requires this network ID in `stackit-cloud-config` to manage Service load balancers.

### Step 1: Retrieve the Provisioned Network ID

Wait for CAPSTK to create the network and populate `StackitCluster.status.network.id`:

```sh
export STACKIT_NETWORK_ID=$(kubectl get stackitcluster "${CLUSTER_NAME}" \
  --namespace "${NAMESPACE}" \
  -o jsonpath='{.status.network.id}')

echo "Managed Network ID: ${STACKIT_NETWORK_ID}"
```

### Step 2: Deploy CCM

You can provide the CCM manifest using either of two methods:

#### Method A: Via ClusterResourceSet Secret (Recommended)

The managed-network template defines a `ClusterResourceSet` named
`${CLUSTER_NAME}-cloud-provider-stackit-scoped`. Create its source Secret named
`${CLUSTER_NAME}-cloud-provider-stackit` in the management cluster. Cluster API
reads the Secret and applies the manifest it contains to the workload cluster.
For a Cluster created from an earlier template, follow the
[migration steps](#migrate-legacy-ccm-resource-sets) instead. Do not apply the
updated template to that Cluster first.

```sh
# Render the addon manifest using envsubst and create the CRS Secret
kubectl create secret generic "${CLUSTER_NAME}-cloud-provider-stackit" \
  --namespace "${NAMESPACE}" \
  --type=addons.cluster.x-k8s.io/resource-set \
  --from-literal=cloud-provider-stackit.yaml="$(envsubst < templates/addons/cloud-provider-stackit.yaml)"
```

To verify the ClusterResourceSet applied the resources:

```sh
kubectl get clusterresourcesetbinding -n "${NAMESPACE}"
```

#### Method B: Direct Apply to the Workload Cluster

Alternatively, retrieve the workload cluster kubeconfig and apply the rendered addon directly:

```sh
clusterctl get kubeconfig "${CLUSTER_NAME}" \
  --namespace "${NAMESPACE}" \
  > "${CLUSTER_NAME}.kubeconfig"

envsubst < templates/addons/cloud-provider-stackit.yaml \
  | kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" apply -f -
```

## Migrate legacy CCM resource sets

A legacy resource set that selects only by the CCM opt-in label value `"true"`
can match every Cluster in its management namespace that has this label.
Cluster API applies the set's CCM manifest to each match. Legacy topology sets
also select by Cluster name. They stop matching when the Cluster's opt-in value
changes to `"scoped"`, the value in the updated templates.

If a legacy set selects only by the opt-in label, migrate every Cluster that it
matches in one maintenance window. If you migrate only some of those Clusters,
the others can keep another Cluster's CCM configuration and credentials.
Replace the legacy sets because Cluster API rejects changes to their selectors.
Complete steps 1 through 3 for the whole namespace before you change any
Cluster labels.

Use `clusterctl`, `kubectl`, `jq` 1.6 or later, `yq` v4, and `envsubst`. Check the
management context with `kubectl config current-context`. Set and export
`NAMESPACE` before you start, and run the procedure once for each management
namespace that has legacy sets. Set and export `CLUSTER_NAME` for the Cluster you
are working on. After you save the manifests, set `CCM_MANIFEST_FILE` to the path
for that Cluster before you run its migration commands. Treat a source Secret
as missing only when the lookup reports `NotFound`.

1. List Clusters with the old CCM opt-in label. Use your install notes to
   choose one CCM delivery method for each Cluster. The method you choose
   determines which instructions to follow in steps 4, 5, 7, and 8. Do not
   choose the method from whether a resource set exists. A Cluster that uses
   direct apply can also have one.

   Record the name and UID of each legacy CCM resource set. Earlier templates
   named the legacy set for each Cluster `${CLUSTER_NAME}-cloud-provider-stackit`.

   ```sh
   kubectl -n "${NAMESPACE}" get clusters \
     -l cluster-api-provider-stackit/cloud-provider-stackit=true \
     -o custom-columns=NAME:.metadata.name
   legacy_crs_json=$(kubectl -n "${NAMESPACE}" get clusterresourcesets -o json) &&
     printf '%s\n' "${legacy_crs_json}" | jq -r '.items[] |
       select(.metadata.name | endswith("-cloud-provider-stackit")) |
       select(.spec.clusterSelector.matchLabels["cluster-api-provider-stackit/cloud-provider-stackit"] == "true") |
       [.metadata.name, .metadata.uid] | @tsv'
   ```

2. Save the intended CCM manifest for each affected Cluster in a private file.
   If a Cluster uses a resource set, save the manifest from its management
   source Secret.

   ```sh
   CCM_MANIFEST_FILE=$(mktemp) &&
     kubectl -n "${NAMESPACE}" get secret "${CLUSTER_NAME}-cloud-provider-stackit" -o json \
       | jq -je '.data["cloud-provider-stackit.yaml"] | select(length > 0) | @base64d' \
       > "${CCM_MANIFEST_FILE}" &&
     printf '%s\n' "${CCM_MANIFEST_FILE}"
   ```

   Use the path the save command prints. If the command fails, do not use the
   file it created. If the save fails for a reason other than `NotFound`,
   fix the error before you continue.

   Skip the next command unless the Cluster uses direct apply or the Secret
   lookup reports `NotFound`. In those cases, use the original manifest or
   render it again from that Cluster's inputs.
   For a managed network, [retrieve the network ID](#step-1-retrieve-the-provisioned-network-id)
   before rendering. Before you save a fresh render, check that every
   [configuration variable](#configuration-variables) is exported and has a value
   for this Cluster. `envsubst` leaves an empty value when a variable is missing.

   ```sh
   CCM_MANIFEST_FILE=$(mktemp) &&
     envsubst < templates/addons/cloud-provider-stackit.yaml > "${CCM_MANIFEST_FILE}" &&
     printf '%s\n' "${CCM_MANIFEST_FILE}"
   ```

   If someone supplied or edited the source Secret, verify that the manifest
   has the intended configuration and credentials for the Cluster. Record each
   manifest path by Cluster name. Confirm you have a saved manifest for every
   affected Cluster before you delete any set.

3. Set `LEGACY_CRS_NAME` to each recorded legacy set name in turn. Delete the
   set and wait for deletion.

   ```sh
   kubectl -n "${NAMESPACE}" delete clusterresourceset "${LEGACY_CRS_NAME}" \
     --wait=true --ignore-not-found
   ```

   Run the `legacy_crs_json` command from step 1 again. Keep the old Cluster
   labels until that command succeeds and lists no legacy CCM resource sets.
   Cluster API uses those labels to find the binding entries it removes.
   The CCM resources already applied to the workload clusters stay in place.

4. For each Cluster that uses a resource set, check its source Secret.
   Deleting the legacy set can delete a source Secret that the set owns.

   ```sh
   kubectl -n "${NAMESPACE}" get secret "${CLUSTER_NAME}-cloud-provider-stackit" \
     -o 'custom-columns=TYPE:.type,DELETION_TIME:.metadata.deletionTimestamp,OWNER_UIDS:.metadata.ownerReferences[*].uid'
   ```

   In the lookup output, `<none>` means the column has no value.
   If the lookup reports an error other than `NotFound`, stop and correct it
   before you continue. Run the following command only if the lookup reports
   `NotFound`.

   ```sh
   kubectl -n "${NAMESPACE}" create secret generic "${CLUSTER_NAME}-cloud-provider-stackit" \
     --type=addons.cluster.x-k8s.io/resource-set \
     --from-file=cloud-provider-stackit.yaml="${CCM_MANIFEST_FILE}"
   ```

   If the lookup finds the Secret, set `LEGACY_CRS_UID` to the UID you recorded
   in step 1 for the legacy set named `${CLUSTER_NAME}-cloud-provider-stackit`.
   If you do not have that UID, stop here. If the lookup shows a deletion
   time or lists `LEGACY_CRS_UID` among the owner UIDs, wait and repeat the
   lookup. Otherwise, reuse the Secret only if the following check prints
   `true`.

   ```sh
   kubectl -n "${NAMESPACE}" get secret "${CLUSTER_NAME}-cloud-provider-stackit" -o json \
     | jq -e --arg uid "${LEGACY_CRS_UID}" --rawfile manifest "${CCM_MANIFEST_FILE}" '
         ($uid | length > 0) and .metadata.deletionTimestamp == null and
         all((.metadata.ownerReferences // [])[]; .uid != $uid) and
         .type == "addons.cluster.x-k8s.io/resource-set" and
         .data == {"cloud-provider-stackit.yaml": ($manifest | @base64)}
       '
   ```

   If the check prints `false`, use the output of the first command to find the
   cause. When the type is `addons.cluster.x-k8s.io/resource-set`, no deletion
   time shows, and the old owner UID is absent, the data differs from the saved
   manifest.

   If the data differs, correct it where you manage the Secret. If the type
   differs, the person or tool that manages the Secret must replace it.
   Kubernetes does not let you change a Secret's type. If the first command
   shows another owner UID, coordinate the replacement with the team that
   manages that resource. Run the reuse check again after you correct or
   replace the Secret.

5. For each Cluster that uses a resource set, label its management `Cluster`
   and apply the scoped set after you create or verify the source Secret.

   ```sh
   kubectl -n "${NAMESPACE}" label cluster "${CLUSTER_NAME}" --overwrite \
     "cluster.x-k8s.io/cluster-name=${CLUSTER_NAME}" \
     'cluster-api-provider-stackit/cloud-provider-stackit=scoped' &&
   envsubst '${CLUSTER_NAME} ${NAMESPACE}' <<'YAML' | kubectl -n "${NAMESPACE}" apply -f -
   apiVersion: addons.cluster.x-k8s.io/v1beta2
   kind: ClusterResourceSet
   metadata:
     name: ${CLUSTER_NAME}-cloud-provider-stackit-scoped
     namespace: ${NAMESPACE}
   spec:
     strategy: Reconcile
     clusterSelector:
       matchLabels:
         cluster.x-k8s.io/cluster-name: ${CLUSTER_NAME}
         cluster-api-provider-stackit/cloud-provider-stackit: "scoped"
     resources:
       - kind: Secret
         name: ${CLUSTER_NAME}-cloud-provider-stackit
   YAML
   ```

6. Get the kubeconfig for each affected workload cluster if you do not have it.
   Use `"${CLUSTER_NAME}.kubeconfig"` for the workload commands below.

   ```sh
   (umask 077; clusterctl get kubeconfig "${CLUSTER_NAME}" -n "${NAMESPACE}" \
     > "${CLUSTER_NAME}.kubeconfig")
   ```

7. For each affected Cluster that uses direct apply, remove the old CCM opt-in
   label and reapply its saved manifest. A legacy set may have overwritten that
   Cluster's CCM resources.

   ```sh
   kubectl -n "${NAMESPACE}" label cluster "${CLUSTER_NAME}" \
     cluster-api-provider-stackit/cloud-provider-stackit- &&
   kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" apply -f "${CCM_MANIFEST_FILE}"
   ```

8. For each Cluster that uses a resource set, check the source Secret's record
   in the new binding. Repeat the command until it prints `true`. If the result
   stays empty or `false`, or the binding lookup keeps reporting `NotFound`,
   check the resource set, the source Secret, and the workload API before
   continuing.

   ```sh
   kubectl -n "${NAMESPACE}" get clusterresourcesetbinding "${CLUSTER_NAME}" -o json \
     | jq -e --arg set "${CLUSTER_NAME}-cloud-provider-stackit-scoped" \
         --arg secret "${CLUSTER_NAME}-cloud-provider-stackit" '
         .spec.bindings[] | select(.clusterResourceSetName == $set) |
         .resources[] | select(.kind == "Secret" and .name == $secret) | .applied == true
       '
   ```

9. For every affected workload cluster, compare its CCM configuration and key
   with the saved manifest. The check prints a match result without printing
   credential values.

   ```sh
   (
     set +x
     saved_config=$(yq -er 'select(.kind == "ConfigMap" and .metadata.name == "stackit-cloud-config") |
       .data["cloud.yaml"] | select(. != "")' "${CCM_MANIFEST_FILE}") &&
     live_config=$(kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" -n kube-system \
       get configmap stackit-cloud-config -o json | jq -er '.data["cloud.yaml"] | select(length > 0)') &&
     saved_key=$(yq -er 'select(.kind == "Secret" and .metadata.name == "stackit-cloud-secret") |
       .data["sa_key.json"] | select(. != "")' "${CCM_MANIFEST_FILE}") &&
     live_key=$(kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" -n kube-system \
       get secret stackit-cloud-secret -o json | jq -er '.data["sa_key.json"] | select(length > 0)') &&
     [ "$saved_config" = "$live_config" ] && [ "$saved_key" = "$live_key" ]
   ) && printf '%s\n' 'CCM configuration and credential match the saved manifest' || {
     printf '%s\n' 'Could not verify the CCM configuration and credential' >&2
     false
   }
   ```

   If the check fails and prints no other error, the live values differ from
   the saved manifest. Apply the saved manifest to the workload cluster, then
   run the check again.

   ```sh
   kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" apply -f "${CCM_MANIFEST_FILE}"
   ```

   Restart the existing CCM Deployment after the check reports a match.

   ```sh
   kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" -n kube-system \
     rollout restart deployment/stackit-cloud-controller-manager &&
   kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" -n kube-system \
     rollout status deployment/stackit-cloud-controller-manager
   ```

If a step fails, correct the problem and resume from that step with the saved
manifests. After you verify every affected CCM rollout, remove the saved
manifests and any kubeconfig files you created for this migration.

---

## CNI Installation

After CCM is deployed and the workload API server is reachable, retrieve the kubeconfig if you have not already:

```sh
clusterctl get kubeconfig "${CLUSTER_NAME}" \
  --namespace "${NAMESPACE}" \
  > "${CLUSTER_NAME}.kubeconfig"
```

Nodes remain in `NotReady` status until a CNI is installed.

### Installing Cilium (Default Tested Path)

Install Cilium using the checked-in values matching the cluster template's pod CIDR:

```sh
make install-workload-cni \
  WORKLOAD_KUBECONFIG="${CLUSTER_NAME}.kubeconfig"
```

Alternatively, install with the Cilium CLI or Helm using `templates/addons/cilium-values.yaml`:

```sh
cilium install \
  --kubeconfig "${CLUSTER_NAME}.kubeconfig" \
  --values templates/addons/cilium-values.yaml
```

### Installing Calico

To install Calico instead:

```sh
make install-workload-cni \
  WORKLOAD_KUBECONFIG="${CLUSTER_NAME}.kubeconfig" \
  STACKIT_WORKLOAD_CNI=calico
```

### Installing a Custom CNI

To apply an arbitrary CNI manifest:

```sh
make install-workload-cni \
  WORKLOAD_KUBECONFIG="${CLUSTER_NAME}.kubeconfig" \
  CNI_MANIFEST=./my-cni.yaml
```

---

## Verification

Verify that the cloud provider Deployment rolled out:

```sh
clusterctl get kubeconfig "${CLUSTER_NAME}" \
  --namespace "${NAMESPACE}" \
  > "${CLUSTER_NAME}.kubeconfig"
```

Install the default tested Cilium CNI:

```sh
make install-workload-cni \
  WORKLOAD_KUBECONFIG="${CLUSTER_NAME}.kubeconfig"
```

The helper waits for the Cilium operator, Cilium DaemonSet, and Cilium Envoy
DaemonSet when present.

To install Calico instead:

```sh
make install-workload-cni \
  WORKLOAD_KUBECONFIG="${CLUSTER_NAME}.kubeconfig" \
  STACKIT_WORKLOAD_CNI=calico
```

To apply a custom CNI manifest:

```sh
make install-workload-cni \
  WORKLOAD_KUBECONFIG="${CLUSTER_NAME}.kubeconfig" \
  CNI_MANIFEST=./my-cni.yaml
```

Custom manifests are applied as-is. The helper cannot know which workload
resources prove that an arbitrary CNI is healthy, so custom CNI users must wait
for their own rollout resources.

## Verification

Verify that the cloud provider Deployment rolled out:

```sh
kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" \
  -n kube-system rollout status deployment/stackit-cloud-controller-manager \
  --timeout=5m
```

Verify Cilium rollout for the default path:

```sh
kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" \
  -n kube-system rollout status deployment/cilium-operator --timeout=10m
kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" \
  -n kube-system rollout status daemonset/cilium --timeout=10m
kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" \
  -n kube-system rollout status daemonset/cilium-envoy --timeout=10m
```

Verify Nodes are Ready and have STACKIT provider IDs:

```sh
kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" get nodes
kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" \
  get nodes \
  -o custom-columns=NAME:.metadata.name,PROVIDER_ID:.spec.providerID
```

Verify the external cloud-provider taint is gone:

```sh
kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" \
  get nodes -o json \
  | jq -e '[.items[].spec.taints[]? | select(.key == "node.cloudprovider.kubernetes.io/uninitialized")] | length == 0'
```

Verify CAPI Machines and workload Nodes agree on STACKIT provider IDs:

```sh
kubectl -n "${NAMESPACE}" \
  get machines,stackitmachines \
  -l "cluster.x-k8s.io/cluster-name=${CLUSTER_NAME}" \
  -o custom-columns=KIND:.kind,NAME:.metadata.name,PROVIDER_ID:.spec.providerID,NODE:.status.nodeRef.name
kubectl --kubeconfig "${CLUSTER_NAME}.kubeconfig" \
  get nodes \
  -o custom-columns=NAME:.metadata.name,PROVIDER_ID:.spec.providerID
```

The e2e workload tests validate this flow by waiting for the embedded
`cloud-provider-stackit` rollout, installing CNI, waiting for Ready Nodes,
checking the external cloud-provider taint is removed, and verifying CAPI
Machine, `StackitMachine`, and Node provider IDs align.

## Production Addon Management

`ClusterResourceSet` is useful for static bootstrap addons such as this tested
cloud-provider installation, but it is not a full addon lifecycle manager. For
production CNI management, prefer Helm, GitOps, or a Cluster API addon provider
that handles upgrades, rollback, and drift reconciliation.
