# Externally Managed Control Plane

`ExternallyManagedControlPlane` is an opt-in (`Alpha`, default `false`) feature gate that allows `cluster-api-provider-stackit` to verify connectivity to an externally managed control plane and mark the parent Cluster API `Cluster` as initialized.

## When to use this feature

**Use this feature only when running CAPSTK with an externally managed control plane — for example, in an OKD deployment** where the control plane is already running (often hosting CAPSTK itself) and Cluster API does not manage control-plane nodes. In that setup, `Cluster.spec.controlPlaneRef` is omitted, so CAPI core keeps `Cluster.status.initialization.controlPlaneInitialized` as `false` and blocks worker `MachineDeployment` provisioning until the `Cluster` status subresource is patched.

**Do not enable this feature for a standard setup.** In a standard Cluster API cluster (such as clusters created from the CAPSTK templates using `KubeadmControlPlane`), CAPI manages the control plane through `Cluster.spec.controlPlaneRef` and sets `controlPlaneInitialized` automatically.

## How it works

With `ExternallyManagedControlPlane` enabled, if `Cluster.spec.controlPlaneRef` is omitted, `StackitCluster.spec.apiServerLoadBalancer.enabled` is `false`, and `StackitCluster.spec.controlPlaneEndpoint.host` is set, CAPSTK verifies TCP reachability to `controlPlaneEndpoint` and patches `Cluster.status.initialization.controlPlaneInitialized` to `true` (and the `ControlPlaneInitialized` condition to `True`).

## Enabling the feature gate

Enable the feature gate on the `capstk-controller-manager` Deployment by adding `--feature-gates=ExternallyManagedControlPlane=true` to the `manager` container arguments.  
For declarative deployments, use the built-in Kustomize overlay at `config/externally-managed-control-plane`:

```sh
kubectl apply -k config/externally-managed-control-plane
```

The overlay extends `config/default` with `config/externally-managed-control-plane/manager_feature_gates_patch.yaml`:

```yaml
- op: add
  path: /spec/template/spec/containers/0/args/-
  value: --feature-gates=ExternallyManagedControlPlane=true
```

The manager `ClusterRole` already includes `clusters/status` (`get`, `update`, `patch`) permissions, so no additional RBAC changes are required.

## Example cluster configuration

```yaml
apiVersion: cluster.x-k8s.io/v1beta2
kind: Cluster
metadata:
  name: external-cp-cluster
  namespace: default
spec:
  infrastructureRef:
    apiGroup: infrastructure.cluster.x-k8s.io
    kind: StackitCluster
    name: external-cp-cluster
  # controlPlaneRef is intentionally omitted
---
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: StackitCluster
metadata:
  name: external-cp-cluster
  namespace: default
spec:
  projectID: <stackit-project-id>
  region: eu01
  credentialsSecretRef:
    name: stackit-credentials
    namespace: default
  network:
    id: <stackit-network-id>
  apiServerLoadBalancer:
    enabled: false
  controlPlaneEndpoint:
    host: api.example.internal
    port: 6443
```
