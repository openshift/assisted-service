# Deploying the operator on a kind cluster

The Infrastructure Operator can run on a kind cluster and will detect and alter its behavior to avoid relying on features only available in OpenShift.

## How to deploy

to run `Kind` a non root user please check follow this [guide](./running_kind_rootless.md) before

### Create a kind cluster

The cluster should be created using a kind config which adds port mappings for ingress on http (port 80)

For example:

```yaml
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
  kubeadmConfigPatches:
  - |
    kind: InitConfiguration
    nodeRegistration:
      kubeletExtraArgs:
        node-labels: "ingress-ready=true"
  extraPortMappings:
  - containerPort: 80
    hostPort: 80
    protocol: TCP
  - containerPort: 443
    hostPort: 443
    protocol: TCP
```

```sh
kind create cluster --config=<path/to/kind-config.yaml>
```

### Create required CRDs

Some CRDs are not included in the Infrastructure Operator CSV and must be installed separately.
For development these CRDs can be installed using copies in the assisted-service repo:

```sh
kubectl apply -f <assisted-service-repo>/hack/crds/
```

This creates the ClusterDeployment, ClusterImageSet, and BareMetalHost CRDs.

### Deploy the nginx ingress controller

An ingress controller is needed to be able to create ingress resources.
The nginx controller can be easily deployed with the following command:

```sh
kubectl apply -f https://raw.githubusercontent.com/kubernetes/ingress-nginx/main/deploy/static/provider/kind/deploy.yaml
```

#### Access from the ingress controller to the assisted-service backend

The operator manages an `assisted-service` NetworkPolicy in the assisted-service namespace that restricts ingress to the service. On non-OpenShift clusters it allows the `kube-system` namespace (where some distributions run ingress-nginx, e.g. RKE2) to reach the backend on TCP 8090 only. OpenShift clusters are unaffected: they keep the existing access rules based on the `network.openshift.io/policy-group` labels.

Enforcement requires a CNI that implements NetworkPolicy (for example Calico or Cilium, or kindnet with NetworkPolicy support in recent kind releases). Without one, the policy is accepted by the API but traffic is not restricted.

Note that the nginx controller installed by the command above runs in the `ingress-nginx` namespace, which the managed `kube-system` rule does not admit. On a policy-enforcing CNI, apply the optional policy below with `<actual-controller-namespace>` set to `ingress-nginx`, but only after the operator deployment below has created the `assisted-installer` namespace (or create that namespace first) — on a fresh cluster, applying earlier fails because the namespace does not exist yet. If you also use the image-service ingress (`imageServiceHostname`), the image service needs its own site-owned policy as well (see below).

The nginx controller can also be deployed to a custom namespace. Check where the controller pods actually run before relying on the managed rule:

```sh
kubectl get pods -A -l app.kubernetes.io/component=controller
```

or inspect the controller workload if your install uses other labels.

If your ingress controller's namespace is not already admitted by the managed policy — the assisted-service namespace itself, or a namespace labelled `network.openshift.io/policy-group: ingress` (ports 8090/8091/9443) or `network.openshift.io/policy-group: monitoring` (port 8090) — it has no access. This includes the `ingress-nginx` placement of the documented install. An administrator can apply a separate, site-owned NetworkPolicy in the assisted-service namespace (do not edit the operator-owned `assisted-service` object) that allows only that namespace to reach the backend:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: assisted-service-ingress-controller
  namespace: <assisted-service-namespace>
spec:
  podSelector:
    matchLabels:
      app: assisted-service
  policyTypes:
    - Ingress
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: <actual-controller-namespace>
      ports:
        - protocol: TCP
          port: 8090
```

Substitute `<assisted-service-namespace>` and `<actual-controller-namespace>` with the real namespaces before applying (`kubectl apply --dry-run=server -f <file>` validates the policy without installing it). The administrator may further constrain the same peer by known controller pod labels. This example is opt-in: install it only if the controller's namespace is not already admitted by the managed policy (see above) and only after the target namespace exists. Do not label arbitrary namespaces as OpenShift ingress/monitoring policy groups to work around this.

The image service has the same constraint. The managed `assisted-image-service` NetworkPolicy admits only the assisted-service namespace and namespaces labelled `network.openshift.io/policy-group: ingress` (TCP 8080/8081) — notably, it does not admit `kube-system`, unlike the `assisted-service` policy on non-OpenShift clusters — and the operator creates the image-service Ingress with target port 8080. If the guide's `imageServiceHostname` ingress must work through the same controller, a separate site-owned policy is needed:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: assisted-image-service-ingress-controller
  namespace: <assisted-service-namespace>
spec:
  podSelector:
    matchLabels:
      app: assisted-image-service
  policyTypes:
    - Ingress
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: <actual-controller-namespace>
      ports:
        - protocol: TCP
          port: 8080
```

Apply this second policy under the same conditions as the first: policy-enforcing CNI, namespace already created, and only for a controller namespace not admitted by the managed `assisted-image-service` policy. Check that policy's admitted namespaces independently from the `assisted-service` policy — for example, a controller in `kube-system` is admitted by the `assisted-service` policy on non-OpenShift clusters but not by the image-service policy.

### Deploy cert-manager

cert-manager is used to create and maintain certificates for use in https services and is required when running on non-OpenShift kubernetes.

```sh
kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.15.1/cert-manager.yaml
```

### Deploy the Infrastructure Operator and related CRDs from the local assisted-service repo

```sh
cd <assisted-service-repo>
kustomize build config/default/ | oc apply -f -
```

This will result in all the required CRDs and RBAC being created as well as an operator deployment.

### Create AgentServiceConfig

An agent service config can now be created which should include the kubernetes-specific fields for ingress hosts and ingress class name:

```yaml
apiVersion: agent-install.openshift.io/v1beta1
kind: AgentServiceConfig
metadata:
  name: agent
spec:
  ingress:
    className: nginx
    assistedServiceHostname: assisted-service.example.com
    imageServiceHostname: image-service.example.com
  databaseStorage:
    accessModes:
    - ReadWriteOnce
    resources:
      requests:
        storage: 8Gi
  filesystemStorage:
    accessModes:
    - ReadWriteOnce
    resources:
      requests:
        storage: 8Gi
  imageStorage:
    accessModes:
    - ReadWriteOnce
    resources:
      requests:
        storage: 10Gi
  osImages:
  - openshiftVersion: "4.15"
    cpuArchitecture: "x86_64"
    url: "https://mirror.openshift.com/pub/openshift-v4/x86_64/dependencies/rhcos/4.15/4.15.0/rhcos-4.15.0-x86_64-live.x86_64.iso"
    version: "415.92.202402130021-0"
```
