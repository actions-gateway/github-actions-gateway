// Package names provides the canonical on-cluster resource names, and the pinned
// actions/runner version, shared between the Gateway Manager Controller (GMC) and
// the Actions Gateway Controller (AGC).
//
// Both controllers must use the same string for the app.kubernetes.io/managed-by
// label on worker pods and agent Secrets, and, on the v1 API, for the AGC
// Deployment name, its ServiceAccount, and the NetworkPolicy that grants it
// Kubernetes API egress: a mismatch silently breaks the v1 NetworkPolicy
// pod-selector match at runtime.
//
// RunnerVersion must likewise match the FROM tag in the root Dockerfile's `worker`
// stage, which the lockstep test in runner_version_test.go enforces.
package names

// ControllerName is the canonical name used for:
//   - the value of app.kubernetes.io/managed-by on worker pods and agent Secrets,
//     under both API versions, because the AGC creates them either way
//   - app.kubernetes.io/name on the AGC's own pods, under both versions, which is
//     what makes it the one selector that reaches a mixed fleet
//   - on v1 ONLY: the AGC Deployment and its app: label, the AGC ServiceAccount,
//     Role and RoleBinding, and the NetworkPolicy that selects AGC pods. v2 mints
//     each of those per gateway as <gateway>-agc from AGCResourceSuffix, so the
//     bare app: label and every v1 resource name carry a different value there.
const ControllerName = "actions-gateway-controller"

// WorkerSAName is the ServiceAccount name assigned to worker pods. The GMC
// creates this ServiceAccount in each tenant namespace and injects it into the
// AGC Deployment via the WORKER_SERVICE_ACCOUNT env var. Both sides must agree
// on this name; a single constant here prevents silent drift.
const WorkerSAName = "actions-gateway-worker"

// RunnerVersion is the pinned actions/runner version embedded in the default
// worker image: cmd/agc/internal/provisioner derives DefaultWorkerImage from it, and
// falls back to it for the version label of a worker image whose reference has no
// tag. The runner version a tenant's spec.workerImage ships is a separate fact,
// detected per RunnerSet and checked against MinRunnerVersion.
//
// It MUST equal the FROM tag in the root Dockerfile's `worker` stage; the
// lockstep test in runner_version_test.go enforces that.
const RunnerVersion = "2.338.2"

// MinRunnerVersion is the lowest actions/runner version GitHub accepts when a
// runner registers; below it GitHub refuses the registration, so a worker image
// shipping an older runner cannot take jobs. Measured 2026-08-11 against the GitHub
// Actions changelog of 2026-06-12, "Minimum version enforcement timeline for
// self-hosted runners": GHEC enforces it fully after a brownout period, GHEC with
// data residency enforces it too, and GHES is unaffected.
//
// This is the registration floor only: GitHub separately requires each new runner
// release be installed within 30 days of publication, a rolling floor no constant
// can track. Bump it alongside RunnerVersion when GitHub publishes a new minimum.
const MinRunnerVersion = "2.329.0"

// WorkerImageRepo is the actions/runner image repository. It matches the ARC
// gha-runner-scale-set default so tenants copy-pasting from ARC manifests see
// the same image name.
const WorkerImageRepo = "ghcr.io/actions/actions-runner"

// WorkerImageDigest is the multi-arch manifest-index digest of WorkerImageRepo
// at RunnerVersion (covers linux/amd64 + linux/arm64). It MUST equal the
// @sha256 in the root Dockerfile `worker` stage's FROM line; the lockstep test
// enforces that. Re-resolve on a version bump with the top-level "Digest:" (the
// OCI image index, not a per-platform one) of:
//
//	docker buildx imagetools inspect ghcr.io/actions/actions-runner:<X.Y.Z>
const WorkerImageDigest = "sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300"

// DefaultWorkerImage is the fully digest-pinned default worker image
// ("<repo>:<version>@<digest>") the AGC pulls when neither the per-RunnerGroup
// workerImage field nor the WORKER_IMAGE environment variable (set by the GMC on
// the AGC Deployment) is set. Digest-pinning is
// secure-by-default: a tag alone is mutable.
const DefaultWorkerImage = WorkerImageRepo + ":" + RunnerVersion + "@" + WorkerImageDigest
