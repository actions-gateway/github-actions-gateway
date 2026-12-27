# Registry pull-through cache — in-cluster container-image mirror (dogfood)

Five [CNCF Distribution](https://github.com/distribution/distribution) instances in pull-through cache mode, one per upstream registry the dogfood e2e suite pulls from.
Workers reach the mirror; the mirror reaches the registry.
It is a **cache**: a miss is fetched upstream and re-populated, so correctness never depends on the cache surviving.

This is the container-image sibling of [`deploy/athens/`](../athens/README.md) (Go modules), and the concrete artifact behind the recommendation in [`docs/operations/security-operations.md`](../../docs/operations/security-operations.md#prefer-an-in-cluster-caching-mirror-first).
It exists so the Kata e2e variant can carry untrusted-PR CI, and it does: every registry pull rides the mirror, the workers' allow-all egress policy is deleted, and their reachable set is cluster DNS, GitHub, and these five Services.
What is measured, and what is not, is [below](#what-is-proven-and-what-is-not).
The operator-facing recipe is [kata-dind-workloads.md § Untrusted pull requests](../../docs/operations/kata-dind-workloads.md#untrusted-pull-requests--the-tight-egress-posture).

## The instances

Proxy mode takes exactly one upstream per registry, so the upstream set is the instance set.
It is five because the e2e job's fetches were measured rather than assumed ([the Q408 plan's §2.2 and §2.5](../../docs/plan/q408-untrusted-pr-egress.md#22-the-inventory)).

| Service (port 5000) | Upstream | What rides it |
|---|---|---|
| `mirror-docker-io` | `registry-1.docker.io` | buildkit, `registry:2`, the kind node image, curl, Vault |
| `mirror-ghcr-io` | `ghcr.io` | the released `gmc` image, and helm's OCI chart pull |
| `mirror-quay-io` | `quay.io` | cert-manager; Calico on that lane |
| `mirror-registry-k8s-io` | `registry.k8s.io` | metrics-server |
| `mirror-gcr-io` | `gcr.io` | buildkit's `distroless/static` base, a manifest resolution rather than a layer transfer |

Every instance answers `GET /v2/` with 200 once ready, which is also what the readiness probe reads.
Every instance refuses `GET /v2/_catalog` with 403, which is what stops one tenant reading the list of what another pulled ([below](#closing-the-repository-catalog)).

**Image identity is unaffected.** Schema-2/OCI digests are content addresses over bytes that carry no registry hostname, so a digest-pinned pull re-verifies client-side and a cosign signature still checks out.
The mirror is trusted for tag-to-digest resolution, exactly as the upstream registry already was.

### Pod spec choices that look optional and are not

- **No Service here is named `registry-*`.** Kubernetes injects `<SVCNAME>_SERVICE_HOST` and `_PORT` into every pod in the namespace, and Distribution reads `REGISTRY_`-prefixed env vars as configuration, so a name that maps onto a real config key (`REGISTRY_HTTP_HOST`, `REGISTRY_HTTP_SECRET`) would be applied silently (measured on 3.1.1).
  The `mirror-` prefix keeps clear of it.
- **The image ships the upstream *development* config** at `/etc/distribution/config.yml`: `log.level: debug`, a debug listener on `:5001` serving pprof and `/metrics`, and `storage.delete.enabled: true`.
  Env overrides replace all three.
  Proxy mode answers `DELETE` with 405 even with delete enabled (measured on 3.1.1); the override removes the dependence on that internal behaviour.
- **`fsGroup` is load-bearing.** The image's `/var/lib/registry` is root-owned, and without it a non-root registry answers every pull with 500 `mkdir /var/lib/registry/docker: permission denied`.
- **No toleration for `dedicated=e2e`**, so the mirrors land on the system node pool and stay reachable while the e2e pool is scaled to zero.

## Storage options

The one thing that varies is where each cache lives, a cost against first-pull latency.

| Variant | Render | Cache across e2e windows | Cost at rest |
|---|---|---|---|
| **Ephemeral** (default) | `kubectl apply -k deploy/registry-mirror` | Discarded, cold on the next window | **$0** |
| **Persistent** | `kubectl apply -k deploy/registry-mirror/overlays/persistent` | Survives, warm on the next window | ~$5/mo (5 × 10 GB Balanced PD, billed while the PVCs exist) |

`scripts/dogfood/e2e-start.sh` applies the ephemeral default and selects the persistent overlay via `REGISTRY_MIRROR_PERSISTENT=1`.
`scripts/dogfood/e2e-stop.sh` scales the instances to zero at the end of the window and leaves everything else standing, so a persistent cache stays warm while the pods cost nothing.

10 GB is the GCE persistent-disk floor rather than a sizing judgement.
The docker.io instance is the one that fills, since `kindest/node` alone is about a gigabyte, while the gcr.io instance holds metadata and nothing else.
Rendering the overlay for only the two busy upstreams is a reasonable way to pay less.

### Reclaiming the disks

The disks bill continuously while the PVCs exist; scaling the pods down does **not** stop it.
To stop paying:

```bash
kubectl delete pvc -n gag-registry-mirror -l app=registry-mirror
```

`standard-rwo` uses the GKE default `Delete` reclaim policy, so removing a PVC deletes the backing disk.
Re-render the persistent overlay to recreate fresh, empty caches.

## Dragonfly back end

[`overlays/dragonfly`](overlays/dragonfly/kustomization.yaml) keeps the five instances and their policies unchanged and sends their upstream traffic through a [Dragonfly](https://d7y.io/) seed peer in `gag-dragonfly`, so layer blobs ride its peer-to-peer (P2P) cache; manifests go direct.
The contract stays the instances': workers never reach Dragonfly, whose proxy forwards to any host and forwards pushes, and its NetworkPolicy admits only these pods.
Each registry container trusts the seed peer's interception CA alone (`SSL_CERT_FILE` and `SSL_CERT_DIR`), and the seed peer verifies upstreams against the public roots, so tag lookups are still checked end to end.
Whoever holds that CA's key can serve the mirrors any content for a tag.
It is stored in `gag-dragonfly`, and anything with cluster-wide Secret read can read it.

The [`dragonfly-backend`](components/dragonfly-backend/kustomization.yaml) component carries the wiring, as a component so it composes with either storage variant.
Each registry container sends all its upstream traffic through the seed peer as an HTTPS proxy, token requests included.
`SSL_CERT_DIR` is what makes the interception CA the only one trusted: with `SSL_CERT_FILE` alone, Go still reads the image's `/etc/ssl/certs`.
`REGISTRY_PROXY_REMOTEURL` stays the real upstream, because Distribution discards a bearer challenge whose realm is not on the remote's own registrable domain (measured on Distribution 3.1.1).
The component needs `deploy/dragonfly-core` applied and its `dragonfly-proxy-ca` ConfigMap in this namespace, or the mirror pods do not start.
Distribution exits if its startup ping of the remote fails, so a mirror pod restarts until the seed peer is ready.

`E2E_MIRROR_BACKEND=dragonfly scripts/dogfood/e2e-start.sh` applies [`deploy/dragonfly-core`](../dragonfly-core/kustomization.yaml), mints the CA on first use, waits for the seed peer, then applies this overlay; it cannot be combined with the persistent one.
The grading and its measurements are in [q539-dragonfly-mirror-backend.md](../../docs/plan/q539-dragonfly-mirror-backend.md).

## What the NetworkPolicies do

Two policies, both additive.
A NetworkPolicy can only add an allowed path, so neither weakens the GMC-managed default-deny that governs worker egress.

- **`e2e-mirror-egress`**, in the tenant namespace, lets workload-labelled pods reach mirror pods on 5000 and names no other destination.
- **`registry-mirror-worker-access`**, in the mirror namespace, makes the tenant namespace on port 5000 the mirror pods' entire accepted ingress.

Neither admits an upstream registry, and that is the point.
A rule that let a worker fall back to the upstream on a cache miss would defeat the enforcement this posture exists to deliver.

The mirror pods' **egress** is deliberately unrestricted.
They carry no `actions-gateway/component=workload` label, so the managed default-deny does not select them and they keep the free egress a pull-through cache needs.
Bounding that by network is not available here: the upstreams are CDN-fronted, GKE Dataplane V2 enforces no FQDN policy on this cluster, and a CIDR allowlist rots.
What bounds it instead is `proxy.remoteurl`, one upstream per instance, fixed in the pod spec.
That is content control rather than host control, and it is why the mirror is stronger than allowlisting the five registries would have been: `docker.io` allowlisted is `docker.io/<anyone>/<anything>`, in both directions.

## Closing the repository catalog

`GET /v2/_catalog` names every repository a mirror has cached, and one manifest fetch is enough to add a repository to that list.
Measured on 2026-08-28 against `registry:3.1.1` at the digest [`base/deployment.yaml`](base/deployment.yaml) pins, run as a pull-through cache with the deployed proxy configuration: cold it answered `{"repositories":[]}`, and after a single fetch of `library/alpine:3.20`, `{"repositories":["library/alpine"]}`.
It is a documented registry API endpoint rather than a side channel, so nothing done to cache timing narrows it.

**Distribution offers no setting that closes it.** 3.1.1 registers the route unconditionally, and its one catalog knob is `catalog.maxentries`, which the config parser raises to a default of 1000 whenever it is set to zero or less — so `REGISTRY_CATALOG_MAXENTRIES=0` still answered 200 with the repository listed, measured on a second instance.
Its only request gate is `auth`, and an access controller applies to every route rather than to one: the mirror serves anonymous pulls to four separately-configured clients ([below](#how-the-job-is-wired-to-these-instances)), so credentials would have to reach all four, and a client that missed them would stop pulling rather than lose the catalog.

So each pod fronts its registry with a deny proxy instead.
[`base/catalog-deny.cfg`](base/catalog-deny.cfg) refuses that one path with 403 and forwards everything else; the registry binds `127.0.0.1:5002`, so the proxy is the only way onto it.
The registry container keeps its probes on 5000, which now traverse the proxy, and that is what makes the failure closed: a proxy that does not start leaves the pod NotReady and its Service without an endpoint, rather than a pod that serves the catalog because its deny did not load.
The proxy probes *itself*, at `/haproxy-up`, which the config answers and never forwards.
Probing it at `/v2/` would not have separated the two: that path is proxied through, so measured with no registry running the proxy answers `/haproxy-up` 200 and `/v2/` 503 in the same state, and a registry fault would restart the healthy proxy.
`monitor-uri` answers 200 unconditionally, which is what isolates the proxy and is also why the registry container keeps its own `/v2/` probes: nothing else traverses the pair.

Measured on 2026-08-29 against both pinned images and the config exactly as `kustomize` renders it — 403 for `/v2/_catalog`, for `?n=100`, for a trailing slash, for `/v2/%5Fcatalog` and `/v2%2F_catalog`, and for the redirect `/v2/./_catalog` lands on; 200 for `GET /v2/`, a real manifest and a tags list; 405 for an upload, unchanged; and a full `docker pull` of `library/alpine:3.20` through the proxy.
The percent-encoded forms are why the rule reads the path through `url_dec`: Go decodes escapes before the route is matched, so an unfronted registry answered `/v2/%5Fcatalog` 200 with the repository listed, and a deny written against the raw path would pass it straight through.

Two checks hold it.
`make registry-mirror-catalog-deny-check` reconciles the six files the posture is spread across — an instance with no deny container, a registry back on the pod network, a port that stopped agreeing, or the worker label named differently by the two halves of the path (Q1030) all fail there — and the `catalog` check in [`e2e-mirror-validate.sh`](../../scripts/dogfood/e2e-mirror-validate.sh) grades it on the cluster beside the manifest fetch, so a deny that also broke pulls cannot pass on the catalog reading alone.

## Two topologies: one shared set, or one set per tenant

What this tree renders is **one mirror set serving one tenant**.
`base/networkpolicy.yaml` names the tenant namespace twice: as `e2e-mirror-egress`'s own `metadata.namespace`, and as the mirror-side ingress policy's `kubernetes.io/metadata.name` peer.
On a cluster with one tenant that is the whole story, and the dogfood cluster has one.
On a cluster with several it is a fork, and the platform administrator owns which way to take it, because it trades disk and upstream bandwidth against what one tenant can learn about another.
The decision itself, with the tenant count and the tenant relationship that settle it, is on the operator page: [kata-dind-workloads.md § Choosing a mirror topology](../../docs/operations/kata-dind-workloads.md#choosing-a-mirror-topology).

| Topology | Render | Mirror sets | What one tenant learns about another |
|---|---|---|---|
| **Shared** | `kubectl apply -k deploy/registry-mirror/overlays/shared-tenants` | one, admitting every managed tenant | whether a repository is already warm in the cache, by timing a blob fetch, [below](#what-a-shared-cache-exposes) |
| **Isolated** (what the default renders) | `kubectl apply -k deploy/registry-mirror`, retargeted once per tenant | one per tenant | nothing through the mirror |

Storage is the other axis and composes with either.
The topology itself lives in [`components/shared-tenants/`](components/shared-tenants/kustomization.yaml), so `overlays/shared-tenants` is it over the ephemeral base and [`overlays/shared-tenants-persistent`](overlays/shared-tenants-persistent/kustomization.yaml) is it over the PVC-backed one; the patch is written once and the two cannot drift.
Under the shared topology the persistent cost does not multiply: one set means five PVCs whatever the tenant count.

Only the mirror-side ingress differs between them.
The worker-side `e2e-mirror-egress` policy lives in the tenant's own namespace, so each tenant needs its own copy under both.

### The shared set

[`components/shared-tenants/`](components/shared-tenants/kustomization.yaml) swaps the mirror-side ingress peer for the GMC's managed-tenant marker, ANDed with the workload label:

```yaml
- namespaceSelector:
    matchLabels:
      actions-gateway.com/tenant: managed
  podSelector:
    matchLabels:
      actions-gateway/component: workload
```

Both selectors are keys of **one** `from` element, which ANDs them.
Split across two elements they would OR, and the result is strictly wider than the base's; the render was read both ways.

That marker is what the GMC's own confinement ValidatingAdmissionPolicies key on ([`api/v2/shared_types.go`](../../api/v2/shared_types.go)), so the mirror reads the same label a platform admin already sets rather than a list of its own.
It also admits tenants created later, automatically: a namespace becomes a mirror client the moment the administrator marks it.
That is the point on a cluster whose tenant set churns and the risk on one where it must not, so the overlay's header carries the `matchExpressions` form that admits a fixed subset instead.

The pod selector is what keeps this narrower than the namespace it admits.
Without it the component would admit any pod in **every** managed tenant namespace, and the GMC's default-deny selects only workload-labelled pods, so a pod without that label is governed by no egress policy at all and reaches whatever it likes.
With it, the mirror's ingress and the worker's egress name the same label.

**It is fail-closed and total**, which is why it needs a reading rather than an argument.
A client that does not carry the label loses the path entirely and cannot pull, and the four wired clients read four separate configurations ([below](#how-the-job-is-wired-to-these-instances)).
Every client in this repository is a container of an AGC-provisioned worker pod, which sets the label unconditionally, but a source read only covers the clients somebody thought of.
[`e2e-mirror-clients.sh`](../../scripts/dogfood/e2e-mirror-clients.sh) reads who actually connected, from the deny proxy's log, and resolves each address to a pod or a node; an address that resolves to nothing is a refusal rather than a pass, because a worker is deleted at the end of its job.
The one exception is an address whose every request was the registry container's probe, a `GET /v2/` carrying a `kube-probe/` User-Agent, which the proxy logs for this purpose.
A host source matches no selector before the Q1026 narrowing or after it, so the narrowing cannot change whether it arrives.
The dogfood cluster's `169.254.4.6`, the `CiliumInternalIP` every node carries ([measured for Q539](../../docs/plan/q539-dragonfly-mirror-backend.md#81-measured-the-worker-policy-holds-and-nothing-else-does)), is that case: in the `v1.9.0-rc.2` and `v1.10.0-rc.2` windows every request it made was a `kube-probe/` `GET /v2/`, so the census exempted it and graded.
It grades every declared instance by name on whether its log was readable, so a window read over four of five mirrors refuses instead of passing as a whole reading.

Each tenant still needs its own worker-side rule.
Copy the `e2e-mirror-egress` document out of [`base/networkpolicy.yaml`](base/networkpolicy.yaml) once per tenant and change `metadata.namespace`; it names no other tenant-specific value.

### Isolated sets

Render this tree once per tenant, giving each its own mirror namespace and retargeting the two namespace values by hand, as [Adopting this outside the dogfood cluster](#adopting-this-outside-the-dogfood-cluster) sets out.

**Do not reach for kustomize's `namespace:` field to do it.** It renders a broken set at exit 0.
Measured on kubectl 1.36.3 / kustomize v5.8.1, an overlay setting `namespace: gag-registry-mirror-tenant-a` over `base`:

- moves `e2e-mirror-egress` into the *mirror* namespace, where it selects no worker, so that tenant gets no egress rule at all;
- leaves both policies' `kubernetes.io/metadata.name` peers naming `gag-registry-mirror` and `gag-dogfood-e2e`, because a namespace named in a label *value* is not a field any transformer rewrites.

The result applies cleanly and the tenant cannot pull anything.

### What a shared cache exposes

The repository list is closed under both topologies ([above](#closing-the-repository-catalog)).
What a shared set still exposes is timing: whether a repository is already in the cache, which says that some other tenant pulled it.

Measured on 2026-08-28 against `registry:3.1.1` at the digest [`base/deployment.yaml`](base/deployment.yaml) pins, run as a pull-through cache with the same proxy configuration, on a laptop rather than on the cluster:

- **Blob timing separates a hit from a miss by an order of magnitude, on two cold samples.** First fetch of `library/alpine`'s layer took 637 ms; the three after it took 13, 11 and 10 ms. `library/busybox` gave 419 ms, then 61, 44 and 70 ms. The miss arm is those two fetches, against the manifest arm's ten, so read the separation rather than the range.
- **Manifest timing does not.** Ten distinct repositories fetched cold and then warm gave medians near 430 ms and 360 ms, with the distributions overlapping (a warm 445 ms against a cold 407 ms).
  A pull-through cache revalidates a manifest upstream on every request, so a manifest hit still pays a round trip.

That was taken from a laptop over the public internet, not from inside a Kata guest across the bridge NAT, which is where an attacker actually sits, so the figures bound the channel rather than measure it.
[`mirror-timing.sh`](../../scripts/e2e/mirror-timing.sh) takes it from that position, in the job on the Kata lane, and reports whether the two arms overlap rather than how far apart their medians sit.
With the catalog closed, this timing is the whole of what a shared set gives away rather than the smaller half of it.

## Keeping off worker nodes

Each mirror carries a required pod anti-affinity against worker pods in every namespace, so a worker that escapes its container cannot rewrite the artifacts other jobs pull ([why](../../docs/operations/security-operations.md#keep-gags-control-plane-off-worker-nodes)).
The scheduler enforces it from both sides: the pod is not placed on a node running a worker, and a new worker is not placed on the pod's node.

On a cluster with one schedulable node, one side would stay `Pending`.
There, and only there, drop the term: apply your own kustomization that names the target you use as its `resources` entry and adds this.
This gives up the protection.

```yaml
patches:
  - target:
      kind: Deployment
    patch: |-
      - op: remove
        path: /spec/template/spec/affinity
```

## Adopting this outside the dogfood cluster

Three values are specific to this cluster, all of them in [`base/networkpolicy.yaml`](base/networkpolicy.yaml), [`base/namespace.yaml`](base/namespace.yaml) and the persistent overlay:

- the tenant namespace `gag-dogfood-e2e`, named twice: as the egress policy's namespace, and as the ingress policy's `kubernetes.io/metadata.name` peer;
- the mirror namespace `gag-registry-mirror`, named in every object;
- `standard-rwo`, the GKE storage class, in the PVCs.

The workload label selector is not cluster-specific: `actions-gateway/component=workload` is what the gateway puts on every worker pod.

## How the job is wired to these instances

The clients live in the e2e job, and no two of them read the same configuration, so the wiring is in four places.
The tenant's [`registry-mirror-wiring` ConfigMap](../dogfood-e2e/base/mirror-wiring.yaml) holds the endpoint set once, in the two forms those clients can read:

| Client | Reads | Covers |
|---|---|---|
| the inner `dockerd` | `daemon.json`, mounted into the dind sidecar | every Docker Hub pull, digest-pinned ones included, which no ref rewrite can restore a local name for |
| `docker pull` of a non-Hub ref | the `<upstream>=<mirror>` map, via [`scripts/lib/registry-mirror.sh`](../../scripts/lib/registry-mirror.sh) | the cert-manager, metrics-server, Calico and released-GMC pulls |
| helm's OCI client | the same map, rewriting the chart ref and adding `--plain-http` | the released chart the upgrade gate installs |
| buildkit | a generated `buildkitd.toml` off the same map | the `Dockerfile`'s base images, which no cache and no `kind load` covers |

`dockerd` mirrors Docker Hub and only Docker Hub, which is why the other four upstreams need the ref rewrite rather than an entry in `daemon.json`.
The rewrite re-tags each image to the ref the caller asked for, so everything downstream is untouched: `docker save`, `kind load`, and the manifests kubelet resolves.

Adopting the wiring elsewhere means the ConfigMap and the two patches in [the Kata overlay](../dogfood-e2e/overlays/kata/kustomization.yaml) that mount it, on top of the three cluster-specific values above.
`make registry-mirror-wiring-check` reconciles that ConfigMap with the instances here, in both directions.

## What is proven, and what is not

The four targets above **render**, on every change to this tree: [`scripts/manifest/check-registry-mirror-render.sh`](../../scripts/manifest/check-registry-mirror-render.sh) builds each one and asserts what the render must contain, as a step in `manifest-validate`.
Rendering is the weakest of the readings on this page and it was the missing one — `manifest-validate` yamllints these files and kubeconforms the standalone ones, so until then a `kustomization.yaml` that did not build first failed on the cluster of whoever ran `kubectl apply -k`.
Exit status is not the assertion: the shared topology's patch replaces the mirror-side `ingress` wholesale, so a second rule added to the base disappears from that render at exit 0.
The gate compares the two renders and names any line the base declares that the shared one lost.
It proves the YAML composes and nothing more: a render cannot show that the peers a policy admits match the pods that actually connect.

The shared topology's ingress peer is **driven**, on the Calico e2e lane, by `E2E_Mirror_SharedTenantsNP` ([`cmd/gmc/test/e2e/mirror_np_test.go`](../../cmd/gmc/test/e2e/mirror_np_test.go), Q1039).
The container stands this overlay up on a kind cluster — the shipped one, with only an `images:` override moving the two Docker Hub pins onto the lane's local registry — and runs three one-shot curl pods at `/v2/` on 5000: a workload-labelled pod in a marked namespace is admitted, an unlabelled pod in that same marked namespace is dropped, and a workload-labelled pod in an unmarked namespace is dropped.
The two negatives are the two halves of the AND the peer expresses, which nothing had read live; before this, [Q1026](https://github.com/actions-gateway/github-actions-gateway/pull/1795) narrowed that peer and merged on the reasoning that no client would be cut off rather than on a reading, because the dogfood window runs the isolated topology and could not produce one.
The positive is also the control: the probe namespaces are deliberately not `gag-dogfood-e2e`, so the base's single-namespace peer would deny it, and a run in which the component silently failed to compose goes red rather than green.
They are Calico-only — kindnet accepts NetworkPolicy objects and does not reliably drop the traffic (Q7b/Q119) — and the apply lives in the suite's `BeforeAll`, so the kindnet lane pays nothing.

What that leaves is the client half.
The lane grades the peer *expression* with a curl pod; it does not grade that a real worker's source address resolves to its workload-labelled pod under GKE Dataplane V2 across the Kata bridge.
That reading is [`scripts/dogfood/e2e-mirror-clients.sh`](../../scripts/dogfood/e2e-mirror-clients.sh), which [`validate-release.sh`](../../scripts/dogfood/validate-release.sh) runs at the end of its e2e leg.
It has graded a pass on both mirror back ends in the `v1.9.0-rc.2` and `v1.10.0-rc.2` windows: on each leg the one worker pod that connected carried the label, and the only other client was the kubelet's probe.
That is a census of the clients one tenant's e2e matrix produces on GKE Dataplane V2, not of every client an adopter might run.

The instances **serve**: 25 of 25 checks on the dogfood cluster on 2026-08-28, five per instance, by [`scripts/dogfood/e2e-mirror-validate.sh`](../../scripts/dogfood/e2e-mirror-validate.sh): Available, `/v2/`, a real upstream manifest, an upload refused with 405, and the bundled image's `:5001` debug listener unbound.
That battery has since gained a sixth check per instance, that `/v2/_catalog` is refused, which has not run on the cluster yet; the deny's own reading is the local one [above](#closing-the-repository-catalog).

The wiring above **rides them** when [`scripts/dogfood/e2e-mirror-hits.sh`](../../scripts/dogfood/e2e-mirror-hits.sh) reports a served content request per instance after a Kata e2e run.
That reading was needed because the tenant still carried an allow-all `e2e-open-egress` policy while the wiring was being proven: a client that ignored its wiring reached its upstream and the run was green either way, and the access log is the one place an unmirrored pull cannot appear.

The posture is **enforced**: on the Kata lane a worker's registry path is these instances or nothing, measured on the dogfood cluster on 2026-08-28.
The tenant's live rules carry zero allow-all, and [`scripts/e2e/egress-negatives.sh`](../../scripts/e2e/egress-negatives.sh) passed all eight of its checks inside a green Kata run: three destinations that answered nothing (a mirrored upstream reached by its own hostname, the plain internet, and the metadata server), each against a control that did answer, so the silence is the policy rather than a worker with no network.
It runs on every run of the lane rather than once, because a policy that stops selecting the worker is invisible in a green suite.
The dind overlay keeps its open-egress policy: it is the explicit trusted-CI fallback, and privileged DinD was never a candidate for untrusted code.
It carries the same wiring, so its pulls ride the mirrors and reach Dragonfly under `E2E_MIRROR_BACKEND=dragonfly`, but nothing stops a client that ignores it, and it sets `E2E_EGRESS_POSTURE=open` so the egress battery reports a skip rather than failing on reachable upstreams.
