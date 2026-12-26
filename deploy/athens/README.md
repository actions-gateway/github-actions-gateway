# Athens — in-cluster Go module cache (dogfood)

Athens proxies `proxy.golang.org` so dogfood CI workers can resolve Go modules without external egress.
It is a **cache**: a miss is fetched upstream and re-populated, so correctness never depends on the cache surviving.
This is dogfood/dev infrastructure, not a shipped product component.

The one thing that varies is **where the cache lives**, which is a cost vs. first-run-latency trade-off.

## Storage options

| Variant | Render | Cache on scale-to-zero | Cost at rest |
|---|---|---|---|
| **Ephemeral** (default) | `kubectl apply -k deploy/athens` | Discarded — cold on next wake | **$0** |
| **Persistent** | `kubectl apply -k deploy/athens/overlays/persistent` | Survives — warm on next wake | ~$2/mo (20 GB Balanced PD, billed while the PVC exists) |

The dogfood cluster idles its system node pool to zero, so with the **ephemeral** default the Athens pod is removed on every idle cycle and the first `vendor-check`/`tidy-check` after a wake re-downloads modules from `proxy.golang.org` (tens of seconds), warming again for the rest of the session.

Choose **persistent** when you dogfood daily and the warm cache is worth the standing disk — persistence is also what enables the "pre-populated / air-gapped / survives-upstream-outages" properties the caching-mirror pattern advertises in [`docs/operations/security-operations.md`](../../docs/operations/security-operations.md).
`scripts/dogfood/setup.sh` selects it via `ATHENS_PERSISTENT=1`.

## Keeping off worker nodes

Athens carries a required pod anti-affinity against worker pods in every namespace, so a worker that escapes its container cannot rewrite the artifacts other jobs pull ([why](../../docs/operations/security-operations.md#keep-gags-control-plane-off-worker-nodes)).
The scheduler enforces it from both sides: the pod is not placed on a node running a worker, and a new worker is not placed on the pod's node.

On a cluster with one schedulable node, one side would stay `Pending`.
There, and only there, drop the term: apply your own kustomization that names `deploy/athens` or its persistent overlay as its `resources` entry and adds this.
This gives up the protection.

```yaml
patches:
  - target:
      kind: Deployment
    patch: |-
      - op: remove
        path: /spec/template/spec/affinity
```

## Reclaiming the disk during long idle stretches

The disk bills continuously while the PVC exists — deleting the pod or scaling the cluster to zero does **not** stop it.
To stop paying, delete the PVC:

```bash
kubectl delete pvc athens-storage -n gag-dogfood
```

The `standard-rwo` StorageClass uses the GKE default `Delete` reclaim policy, so removing the PVC deletes the backing PD.
Re-render the persistent overlay to recreate a fresh (empty) cache next time.

## How Athens fetches and serves modules

Athens fetches upstream modules through `proxy.golang.org`, not direct from version control, via `ATHENS_GO_BINARY_ENV_VARS=GOPROXY=https://proxy.golang.org,direct`.
Athens' built-in default (`GoBinaryEnvVars = ["GOPROXY=direct"]`) makes its bundled, older Go rebuild each zip, and for a module declaring a newer `go` directive that Go computes a different hash than the notarized one, so Athens' own checksum check rejects the rebuild.
A container-level `GOPROXY` env var does not work, because Athens overrides it for the subprocess with this setting.
Athens splits the setting on `;`, so the `,direct` fallback stays inside the `GOPROXY` value.

Workers reach Athens over plain HTTP on port 3000, and that is intentional: Athens serves public module zips, and integrity is the Go toolchain's `go.sum` check on every download.
Revisit it if Athens is shared across tenants or made to serve private modules.
