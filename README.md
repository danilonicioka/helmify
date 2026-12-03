# Standardized Helm Chart

This Helm chart is a standardized template designed for applications deployed at **Organization**, especially when targeting **Red Hat OpenShift**. It serves as a base blueprint for developers, incorporating container security best practices and strict compliance with core architectural rules.

## Core Architectural Design Rules

This chart enforces a clean separation between the infrastructure blueprint (templates), the structural baseline (`values.yaml`), and the operational overlay (`values-env.yaml`).

### Dual-File Configuration Architecture
Helmify generates two separate values files to prevent merge conflicts between base blueprints and environment-specific data:
1. **`values.yaml` (Clean Base):** Lives inside the chart directory. Contains structural skeleton configurations like `replicas`, base container images (`image.repository` and `image.tag` for main workloads, `initContainers`, and `extraContainers`), and route structures. It is completely stripped of environment-specific overrides (like `env`, `probes`, `resources`), allowing standalone chart linting and template rendering.
2. **`values-env.yaml` (Operational Overlay):** Generated outside the chart directory. Contains all highly-customizable and environment-specific data (e.g., `config.env`, `secrets.env`, `probes`, `autoscaling`, `resources`, `scheduling`, `command`, `args`). Use this as the base to create your `values-prd.yaml` or `values-hml.yaml`.

### Environment & Config Management
Enforces a single source of truth using two distinct configuration levels within the operational overlay:
1. **Global (`global.config.env`):** Used in multi-deployment charts for shared variables across all components (e.g., `TZ: "America/Belem"`). Generates a shared configmap (`<chart>-global-cm`) mounted across workloads.
2. **Component-Specific (`deploys.<name>.config.env`):** Variables unique to that specific workload. In single-deployment charts, `TZ: "America/Belem"` is automatically placed directly in the component's `config.env`, keeping `global.config.env` empty to avoid creating an unnecessary separate global ConfigMap.

### Deterministic Rollouts
**Immutable Config Strategy:** Any change to configurations in `values-env.yaml` triggers a rolling update using SHA256 checksums in the Pod template annotations:
- `checksum/configmaps`
- `checksum/secrets`

---

## Configuration Structure

The configuration is organized into standardized sections for each component:

### 1. Core Workload Settings
Defines the `replicas`, custom `labels`, `annotations`, and the container `image` repository/tag.
- **Dynamic Image Pull Secrets:** You can automatically generate a `kubernetes.io/dockerconfigjson` secret for your private registry by setting `global.imageCredentials.create: true` and passing the password via CI (`--set global.imageCredentials.password=$PASSWORD`). The chart automatically mounts this generated secret alongside any explicit component-level `pullSecrets`.

### 2. Application Configuration
Defines environment variables for the container using two maps:
- `cm`: Non-sensitive configuration variables.
- `secret`: Sensitive variables.

### 3. Routing & Networking
Configures the internal Kubernetes `service` (ports and type) and OpenShift routes:
- **Service Toggle (`service.enabled`):** Enabled by default (`true`). Setting `service.enabled: false` completely suppresses the Kubernetes `Service`, container `ports:` in the Deployment, and OpenShift `Route` generation for background workers, queue consumers (e.g. Celery workers), or components that do not expose network endpoints.
- **Primary Port:** The main service port (default: 8080).
- **Decoupled Container Port:** By default, `port` configures both the Service port and the underlying container port. To expose a different port on the Service (e.g. `port: 80`) while keeping the container listening on another (e.g. `containerPort: 8080`), define `containerPort` inside `service.ports.<name>`.
- **Additional Ports:** Multiple named ports can be declared with varying protocols (e.g. `metrics:9090:TCP`).
- **Unified Routes Map (`routes:`):** Define arbitrary named OpenShift Routes under `routes.<name>`.
  - Special conventions: `default` creates Route `{{ component }}`, `internal` creates `{{ component }}-int`, `external` creates `{{ component }}-ext`. Any other key creates `{{ component }}-<name>`.
  - Legacy `route:` structure (`default`, `internal`, `external`, `additional`) is fully supported for backward compatibility.

### 4. Volumes & Storage
Flexible multi-volume definition under `volumes:`:
- **Unified Volumes Map (`volumes:`):** Define multiple persistent or ephemeral volumes under `volumes.<name>`.
  - `mountPath`: Mount location inside the container.
  - `storageRequest`: Storage size for PVC (default: 1Gi).
  - `accessMode` & `storageClass`: Standard PVC parameters.
  - `ephemeral: true`: Mounts an `emptyDir` scratch disk without creating a PVC.
  - `existingClaim`: Mounts a pre-existing PVC by claim name.
  - `enabled: false`: Selectively disables the volume and its mounts.
- Legacy `persistence:` structure is fully supported for backward compatibility.

### 5. Sidecars & Init Containers
Supports deploying arbitrary sidecars and initialization tasks:
- `extraContainers`: Dynamically injects sidecar containers into the Pod lifecycle.
- `initContainers`: Injects initialization containers that run prior to the main workload.
Both systems use a generic structural mapping that securely scopes `envFrom` (ConfigMap and Secret injection) and `volumeMounts` directly to the specific container, preventing sidecars from leaking configuration into the main global scope. Each container can be conditionally disabled with `enabled: false` (defaults to `true` when omitted), completely suppressing its container definition, associated volumes, PVCs, ConfigMaps, Secrets, and OpenTelemetry Instrumentation CRDs.

### 6. Resources & Ephemeral Storage Enforcement
Defines CPU, Memory, and Ephemeral Storage `requests` and `limits`.
- **Ephemeral Storage Limits (Eviction Prevention):** Enforces `limits.ephemeral-storage: "1Gi"` and `requests.ephemeral-storage: "512Mi"`. When a rogue container produces excessive temporary files in `/tmp`, logs, or `emptyDir` scratch volumes, the Kubelet evicts only that specific pod instead of triggering node-wide disk pressure evictions across other neighbor pods.

### 7. Event-Driven Autoscaling (KEDA)
Optionally configure advanced event-driven autoscaling using KEDA by overriding the standard HPA configuration.

```yaml
keda:
  enabled: true
  minReplicas: 1
  maxReplicas: 5
  pollingInterval: 30
  cooldownPeriod: 300
  triggers:
    - type: rabbitmq
      metadata:
        queueName: "my-queue"
        queueLength: "5"
  triggerAuth:
    secretTargetRef:
      - parameter: host
        name: "my-secret"
        key: "RABBITMQ_URL"
```

### 6. Tiered "Fail-Fast" Health Probes
Standardized `tcpSocket` or `httpGet` probes (defaulting to the `http` named port) with resilient timeouts. Uses a generous `startupProbe` to allow slow applications to initialize, while keeping `livenessProbe` and `readinessProbe` dormant until ready. Default values are hardcoded for high availability (`initialDelaySeconds: 0`, `periodSeconds: 5`, `failureThreshold: 30`, `successThreshold: 1`).

### 7. Lifecycle & HA Strategy
Deployment strategies such as `RollingUpdate` (stateless apps) or `Recreate` (stateful applications using ReadWriteOnce persistence).

### 8. Persistence
Provides dynamic provisioning of PVCs. Supports ephemeral storage via `emptyDir` or persistent volumes via `storageRequest` and `mountPath`.

### 9. Scheduling & Node Assignment
Manages `imagePullSecrets`, `nodeSelector`, `tolerations`, and `affinity` rules (like podAntiAffinity to ensure pods are scheduled across different nodes).

### 10. Custom Files
Allows mounting arbitrary configuration files (like `nginx.conf` or keystores) directly from ConfigMaps or Secrets into the container via the `files` block.

### 11. OpenTelemetry Auto-Instrumentation
Natively integrates with the OpenTelemetry Operator. By simply enabling `instrumentation` on the main workload or `extraContainers`, the chart generates `Instrumentation` CRDs and automatically links them to the pod using `container-names` logic, ensuring agents are cleanly injected only to the desired containers.

---

## Usage

Other developers can copy the `<CHART_NAME>` folder, rename the references inside `Chart.yaml` and `values.yaml`, and start customising it immediately.

To lint and render templates during local development:
```bash
helm lint ./<CHART_NAME>
helm template ./<CHART_NAME>
```

### Generating Charts via Helmify API

By default (`X-Use-Central-Chart: true`), Helmify generates a **lean repository** (`Chart.yaml`, `values-env.yaml`, `values-ca.yaml`, `.gitlab-ci.yml`, `README.md`) at the archive root referencing the centralized OCI chart (`central`) published to Quay, without copying `chart/templates/`. To generate a legacy standalone chart with local templates, pass `-H "X-Use-Central-Chart: false"`.

To convert an existing Helm chart or Kubernetes manifests into a standardized chart using the Helmify endpoint:

```bash
# 1. From raw Kubernetes manifests (lean central-chart mode by default):
cat manifests.yaml | curl -k -X POST "https://helmify.apps.ocp-dev.i.tj.pa.gov.br/v1/generate" \
  -H "X-Chart-Name: myapp" \
  -H "Content-Type: text/yaml" \
  --data-binary @- \
  --output chart.tar.gz

# 2. From an existing Helm chart using helm template (pass X-Use-Central-Chart: false for legacy local templates):
# IMPORTANT: Always provide the chart name as the release name (e.g., 'helm template myapp ./chart').
# If you omit the release name ('helm template ./chart'), Helm defaults the release name to 'release-name',
# which prepends 'release-name-' to all generated component manifests.
helm template myapp ./chart | curl -k -X POST "https://helmify.apps.ocp-dev.i.tj.pa.gov.br/v1/generate" \
  -H "X-Chart-Name: myapp" \
  -H "X-Use-Central-Chart: true" \
  -H "Content-Type: text/yaml" \
  --data-binary @- \
  --output chart.tar.gz
```
