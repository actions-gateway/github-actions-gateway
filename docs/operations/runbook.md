# Production Runbook

> **Audience:** Platform engineer

For initial setup steps see [Getting Started](../getting-started.md).
For detailed symptom → diagnosis steps see [Troubleshooting](troubleshooting.md).

**Addressing the AGC.** Every AGC control-plane object is named per gateway, as `<gateway>-agc`: the Deployment, the ServiceAccount, the Service, the RoleBinding and the AGC NetworkPolicy.
A `team-a-gateway` tenant therefore addresses `deploy/team-a-gateway-agc`, `sa/team-a-gateway-agc`, and so on.
Commands below use `<gateway>`; substitute your own gateway name.

**Selecting AGC pods.** The bare `app` label carries the per-gateway name, so selecting on it by the fixed name finds nothing.
The recommended `app.kubernetes.io/name` label is `actions-gateway-controller` on every gateway, so `-l app.kubernetes.io/name=actions-gateway-controller` selects them all and is what the commands below use.

---

## Day-2 Operations

### Adding a Tenant

1. Ensure the tenant namespace exists: `kubectl get namespace <namespace>`.
2. Have the tenant create the GitHub App Secret in their namespace.
   See [Getting Started §3](../getting-started.md#3-create-a-github-app-credential-secret).
3. Have the tenant create the gateway CRs: an `ActionsGateway` and its `RunnerSet`s.
   See [Getting Started §4](../getting-started.md#4-create-your-gateway-and-runner-set).
4. Confirm the GMC has provisioned resources within ~30 seconds:
   ```sh
   kubectl get actionsgateway -n <namespace>
   kubectl get deploy,hpa,networkpolicy,resourcequota -n <namespace>
   ```
5. Confirm the `Ready=True` condition on the `ActionsGateway` CR.

No cluster-admin involvement is required after initial GMC deployment.

---

### Adjusting Tenant Quota

The namespace `ResourceQuota` is **platform-owned** — it is not a field on the `ActionsGateway` CR.
Edit the `ResourceQuota` object on the tenant namespace directly (or through your GitOps / tenant-operator stack, if that is what manages it):

```sh
kubectl edit resourcequota -n <namespace> <quota-name>
# Update spec.hard values, save and exit
```

The change takes effect immediately.
Running jobs are not interrupted; the new quota applies on the next pod creation attempt.
The gateway reads remaining quota and reacts to exhaustion but never writes the quota itself.
A set folds live quota headroom into the capacity it advertises to GitHub on every long poll, so a job the quota can't place stays queued at GitHub rather than being assigned.
If headroom is lost after assignment, the pod create is retried in place (`maxQuotaRetries` × `quotaRetryDelay`), and once that budget runs out the listener retries the job on a later poll.
Watch `actions_gateway_scaleset_capacity_withheld{reason="quota"}` and `actions_gateway_quota_retries_exhausted_total`.

---

### Scaling a set's worker ceiling

```sh
kubectl patch runnerset -n <namespace> <name> --type=merge -p '{"spec":{"maxWorkers":<count>}}'
```

With `spec.priorityTiers` set, the last threshold is the ceiling instead of `maxWorkers`.
The AGC reads the ceiling on the next long poll, so no restart is needed.
Raise the namespace `ResourceQuota` with it, or the extra slots are withheld as `quota` ([sizing](resourcequota-sizing.md)).

---

### Rotating GitHub App Credentials

See [Getting Started — Rotating GitHub App Credentials](../getting-started.md#rotating-github-app-credentials) for the full procedure.

In brief: create a new Secret with the new private key, then change `spec.credentials.githubApp.name` in the `ActionsGateway` CR to reference the new Secret.
The GMC detects the Secret reference change and rolls the AGC Deployment.
Do not update the existing Secret in-place; the GMC does not watch Secret contents, only the reference.

---

## Alerting

Reference the SLO targets in [Appendix A](../design/appendix-a-capacity-slos.md) for threshold derivation.

The alerts below cover availability and SLO breaches.
For **abuse and compromise** detection (eviction-retry loops, proxy slowloris, credential harvesting), see [security-operations.md](security-operations.md).

### Which Metrics to Alert On

| Metric | Recommended threshold | Severity | Notes |
| --- | --- | --- | --- |
| `actions_gateway_token_refresh_errors_total` | rate > 1/hour per namespace | Page | Token expiry causes session failures within ~1 hour |
| `actions_gateway_pod_creation_latency_seconds` p95 | > 15s | Ticket | SLO target from Appendix A |
| `actions_gateway_pod_creation_latency_seconds` p99 | > 60s | Page | Indicates scheduling stall or quota exhaustion |
| `actions_gateway_eviction_retries_exhausted_total` | rate > 0 | Ticket | Each increment requires a manual re-run |
| `actions_gateway_eviction_rerun_outcomes_total` `result="failed"` share per cause | > 50% over 7d, at least 5 re-runs | Ticket | Re-running is not clearing that cause: it is misclassified |
| `actions_gateway_scaleset_session_open` | = 0 for a RunnerSet, for 10m | Page | Scale-set listener holds no session; jobs queue indefinitely |
| `actions_gateway_message_poll_errors_total` | more than 10 in 15m per namespace, for 10m | Ticket | Most of a listener's polls failing while its session is open |
| `controller_runtime_reconcile_errors_total` | rate > 1/5min | Ticket | Persistent reconcile failure; resources may be stale |
| `ActionsGateway` condition `RateLimited=True` | duration > 10 minutes | Page | Installation is over API budget |
| Proxy HPA `TARGETS: <unknown>` | any | Ticket | HPA metric broken; autoscaling not working |
| AGC pod OOMKilled | any | Page | AGC has no active sessions while restarting |

### Page-Worthy vs. Ticket-Worthy

**Page** (requires immediate response, typically < 15 minutes):

- `scaleset_session_open = 0` for 10 minutes — the listener holds no session, so no jobs can be acquired until fixed.
- `token_refresh_errors_total` spiking — token will expire within ~1 hour.
- `pod_creation_latency p99 > 60s` — scheduling is stalled.
- `RateLimited` condition > 10 minutes — installation is over budget.
- AGC pod in `OOMKilled` / `CrashLoopBackOff`.

**Ticket** (respond within next business day):

- `pod_creation_latency p95 > 15s` — degraded but jobs are completing.
- `eviction_retries_exhausted_total` incrementing — jobs require manual re-run.
- `reconcile_errors_total` non-zero — investigate before it becomes a page.
- HPA metric unknown — autoscaling broken; proxy may not handle burst load.

---

## Alert Rule Reference

Every alert shipped in the reference [`PrometheusRule`](../../deploy/monitoring/prometheusrule.yaml) (reproduced in [Recommended Alert Rules](observability-alerting.md#recommended-alert-rules)) carries a `runbook_url` annotation that resolves to the matching entry below, so on-call lands on a response procedure rather than just the alert's `summary`/`description`.
Severity classes follow [Page-Worthy vs. Ticket-Worthy](#page-worthy-vs-ticket-worthy).

### ActionsGatewayTokenRefreshErrors

**Page.** GitHub App token refresh has been failing; sessions will fail once the current token expires (~1 hour).
See [Token Refresh Errors Spiking](troubleshooting.md#token-refresh-errors-spiking).

### ActionsGatewayPodCreationLatencyP99

**Page.** p99 pod-creation latency has breached the 60s SLO, indicating a scheduling stall or quota exhaustion.
Triage with [`pod_creation_latency_seconds p95 > 15s`](#pod_creation_latency_seconds-p95--15s).

### ActionsGatewayPodCreationLatencyP95

**Ticket.** p95 pod-creation latency has breached the 15s SLO — degraded but jobs still complete.
Triage with [`pod_creation_latency_seconds p95 > 15s`](#pod_creation_latency_seconds-p95--15s).

### ActionsGatewayEvictionRetriesExhausted

**Ticket.** A job's eviction-retry budget is exhausted and the job requires a manual re-run.
A set with `maxEvictionRetries: 0` does not fire it; its disruptions count as `eviction_rerun_withheld_total{reason="retries_disabled"}`.
See [Evicted Worker Pods Exhausting Retry Budget](troubleshooting.md#evicted-worker-pods-exhausting-retry-budget).

### ActionsGatewayRetryCauseMisclassified

**Ticket.** More than half of GAG's re-runs for one cause on a set failed again over 7 days, counting at least 5, so re-running is not clearing what the cause names.
For `cause="oom"` the raised memory limit is not enough, something above the runner ran out again ([how to tell](worker-rightsizing.md#which-limit-ran-out)), or the jobs fail for something else after their limit was raised: read the jobs behind the `MemoryLimitRaisedForRetry` Events, and see [When a job runs out of memory](worker-rightsizing.md#when-a-job-runs-out-of-memory).
For a disruption cause, the re-runs are being disrupted again or the jobs fail on their own; see [Which Disruptions Auto-Re-Run a Job](troubleshooting.md#which-disruptions-auto-re-run-a-job-and-which-never-do).
The per-job `same_class_again` withhold already stops one job being retried twice for memory; this alert is the same reading across jobs.

### ActionsGatewayQuotaRetriesExhausted

**Ticket.** A job's quota-retry budget is exhausted — worker pod creation kept being rejected by the namespace `ResourceQuota` — and the job was abandoned and requires a manual re-run.
Raise the quota or lower `maxWorkers` — see [Jobs Failing Due to Namespace ResourceQuota Exhaustion](troubleshooting.md#jobs-failing-due-to-namespace-resourcequota-exhaustion) and [Adjusting Tenant Quota](#adjusting-tenant-quota).

### ActionsGatewayWorkerQuotaExceeded

**Page.** The namespace `ResourceQuota` is rejecting worker pods, so acquired jobs cannot schedule.
Raise the quota or lower `maxWorkers` — see [Jobs Failing Due to Namespace ResourceQuota Exhaustion](troubleshooting.md#jobs-failing-due-to-namespace-resourcequota-exhaustion) and [Adjusting Tenant Quota](#adjusting-tenant-quota).

### ActionsGatewayProxyQuotaExceeded

**Page.** The `ResourceQuota` is holding the egress proxy pool below the HPA's target.
Raise the quota or lower the `EgressProxy`'s `spec.maxReplicas` — see [Proxy Pool Not Scaling](troubleshooting.md#proxy-pool-not-scaling).

### ActionsGatewayQuotaPressure

**Ticket.** A proxy or worker pool cannot reach its configured ceiling within the namespace `ResourceQuota` headroom.
Plan a quota increase before the next load spike — see [Adjusting Tenant Quota](#adjusting-tenant-quota) and [Jobs Failing Due to Namespace ResourceQuota Exhaustion](troubleshooting.md#jobs-failing-due-to-namespace-resourcequota-exhaustion).

### ActionsGatewayReconcileErrors

**Ticket.** A controller is logging sustained reconcile errors and owned resources may be stale.
See [GMC Not Provisioning Tenant Resources](troubleshooting.md#gmc-not-provisioning-tenant-resources).

### ActionsGatewayWorkersUnschedulable

**Page.** Worker pods are stuck `Pending` past the scheduling grace because the scheduler cannot place them (no matching node / affinity / taints — not quota); capacity is not materializing.
See [RunnerSet Reports WorkersUnschedulable](troubleshooting.md#runnerset-reports-workersunschedulable) and [Worker Pods Stuck Pending](troubleshooting.md#worker-pods-stuck-pending).

### ActionsGatewayWorkersNotStarting

**Page.** Worker pods were placed on a node and the kubelet could not start them, almost always a `workerImage` that will not pull.
The `RunnerSet`'s `WorkersNotStarting` condition message carries the kubelet's own text, which names the image, so read that before anything else:

```bash
kubectl get runnerset <set> -n <namespace> \
  -o jsonpath='{.status.conditions[?(@.type=="WorkersNotStarting")].message}'
```

Distinct from `ActionsGatewayWorkersUnschedulable`, and the two can never fire for the same pod: that one is the scheduler refusing to place a pod, this one is a pod already placed whose container never ran.
Chasing nodes, taints or quota here wastes the window.
Without `spec.capacityGate` nothing throttles intake, so each further job the set acquires repeats the cycle and spends a single-use runner registration on every one.
See [The Reason Is `PodsNotStarting`: the Image Will Not Pull](troubleshooting.md#the-reason-is-podsnotstarting-the-image-will-not-pull).

### ActionsGatewayEgressRulesStale

**Page.** The GitHub IP ranges or storage account names in an `EgressProxy`'s allowlist have not refreshed within the staleness window, so it may drift from what GitHub publishes.
The two are timed apart, and the condition's message says which is old.
With reason `RefreshNeverSucceeded` it is worse, because the GMC has loaded none.
A `CIDR`-mode pool then denies all GitHub egress and jobs stay queued; an FQDN-mode pool runs jobs whose log, cache and artifact uploads fail.
See [ActionsGateway Reports EgressRulesStale](troubleshooting.md#actionsgateway-reports-egressrulesstale).

### ActionsGatewayDirectEgressRulesStale

**Page.** A v2 `ActionsGateway` with no `defaultProxyRef` reaches GitHub through the allowlist on its own AGC and direct-egress `NetworkPolicies`, and that allowlist has not refreshed within the staleness window.
With reason `RefreshNeverSucceeded`, or a message saying the GMC serves no ranges, read the message before acting: a policy that keeps the rules it was last programmed with still reaches GitHub, and one named as carrying no GitHub rule denies it now.
See [ActionsGateway Reports EgressRulesStale](troubleshooting.md#actionsgateway-reports-egressrulesstale).

### ActionsGatewayGitHubEgressIncomplete

**Ticket.** A referring gateway names a GitHub Enterprise Server host the `EgressProxy` pool's egress allowlist cannot reach, so that tenant's GitHub traffic is denied and it acquires no jobs.
The condition's reason says which fix it needs, and neither self-heals.
`ApplianceRangesRequired` is a `CIDR`-mode pool: the appliance's ranges are knowable only to you, so supply them in `spec.destinationCIDRs` (a platform admin must allowlist them first) or switch the pool to an FQDN egress mode.
`GitHubHostNotAllowlisted` is a host the platform egress allowlist does not cover: a platform admin adds it to the chart's `allowedEgressFQDNs` (`--allowed-egress-fqdns`) and runs `helm upgrade`.
See [A GHES Tenant's Traffic Never Reaches the Appliance](troubleshooting.md#a-ghes-tenants-traffic-never-reaches-the-appliance).

### ActionsGatewayScaleSetNameCollision

**Page.** Two tenants are driving one scale set at GitHub right now, and each is acquiring the other's jobs: another organization's workflow content runs in the wrong namespace, against the wrong quota, egressing from the wrong attributed IPs.
Admission rejects every new such pair, so this one predates the guard (an upgrade from before `v1.5.0`, or from before `v2.0.0` where one gateway spells the host `www.github.com` or `api.github.com`) or was applied while the validating webhook was uninstalled.
It will not self-heal, and the condition names only the alerting gateway's own runner sets: the other holder is in the GMC log, because gateway status is tenant-readable.
See [`ActionsGateway` Reports `ScaleSetNameCollision`](troubleshooting.md#actionsgateway-reports-scalesetnamecollision).

### ActionsGatewayScaleSetProvisioningStalled

**Page.** A listener is receiving `JobAssigned` messages but has provisioned no worker pods, so assigned jobs will not start.
It needs jobs to be assigned, so a listener whose poll keeps failing is covered by [ActionsGatewayMessagePollFailing](#actionsgatewaymessagepollfailing) instead, and one that holds no session at all by [ActionsGatewayScaleSetNoSession](#actionsgatewayscalesetnosession).
Respond with [Scale-set provisioning stalled](#scale-set-provisioning-stalled).

### ActionsGatewayScaleSetNoSession

**Page.** A scale-set listener has held no message session for 10 minutes, so GitHub delivers it no jobs and they queue indefinitely.
Such a listener never reaches the queue: it counts no poll error and is assigned nothing, so no other rule fires.

1. Read the cause: `kubectl describe runnerset <name> -n <namespace>`.
   A failed start leaves `Ready=False` with reason `NoActiveSessions` (or `RunnerGroupNotFound`) and a `ScaleSetListenerStartFailed` Event whose message names the step that failed.
2. If the Event or `Degraded=True` says unauthorized, the GitHub App credentials were revoked or lack access: see [Token Refresh Errors Spiking](troubleshooting.md#token-refresh-errors-spiking).
3. If the RunnerSet is `Ready=True` but the gauge is 0, the session expired and its re-create inside the poll loop is failing: the AGC log shows `scaleset: re-create session failed` with the cause.
4. A failure to reach GitHub at all is a network problem: see [Network Connectivity Failures](troubleshooting.md#network-connectivity-failures).
5. During a rollout the new AGC reads 0 while its predecessor still holds the session, which normally frees when the old pod exits.
   A 0 that outlasts the rollout can be a session the old pod leaked on shutdown, which holds until GitHub expires it (Q968).

### ActionsGatewayMessagePollFailing

**Ticket.** More than 10 `GetMessage` long polls have failed in 15 minutes, sustained for 10 minutes, in one namespace.
A listener whose polls fail is delivered nothing, so jobs queue at GitHub, and on a scale set nothing else alerts on it: [ActionsGatewayScaleSetProvisioningStalled](#actionsgatewayscalesetprovisioningstalled) needs jobs to be assigned first.

1. Read the `reason` label: `sum by (reason) (increase(actions_gateway_message_poll_errors_total{namespace="<namespace>"}[15m]))`.
2. `timeout` is a long poll GitHub accepted and never answered within the 55-second response deadline, the black-holed-connection class: check the egress path to GitHub, and the egress proxy if the tenant has one.
3. `rate_limited` is a 429: the RunnerSet's `RateLimited` condition trips once an episode passes ten minutes (`kubectl get runnerset -n <namespace> -o yaml`).
4. `other` is any remaining transport or decode error: see [Network Connectivity Failures](troubleshooting.md#network-connectivity-failures).
5. On the tenant dashboard, a flat assigned rate beside an advertised capacity above 0 fits a listener that is not taking work; the Actions page on GitHub shows whether jobs are waiting, which [no metric does](observability-metrics.md#scale-set-acquisition-tier-q264).

A rejected credential is not counted here, because the listener heals a 401/403 rather than retrying the poll: it shows as [ActionsGatewayTokenRefreshErrors](#actionsgatewaytokenrefresherrors) or the RunnerSet's `Degraded=True`.
Nor is a listener that cannot open its session at all: that is [ActionsGatewayScaleSetNoSession](#actionsgatewayscalesetnosession).
The threshold sums every set in the namespace, so a namespace with several sets reaches it sooner than one listener failing alone would.

### ActionsGatewayScaleSetNotRetired

**Ticket.** A `RunnerSet` was renamed or deleted, and its old scale-set name was released without a clean drain, so jobs or the scale set may be left at GitHub.
The next tenant to use that name in the same organization receives them, so act before somebody takes it.
The alert's `outcome` label and the `ScaleSetDrainTimedOut` or `ScaleSetNotDeleted` Event say what happened; then [retire the scale set by hand](security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted).
The alert clears an hour after the retirement.

### ActionsGatewayScaleSetProvisionErrors

**Ticket.** A listener is failing to provision worker pods (JIT-config mint or pod create) at a sustained rate.
A transient failure retries on a later poll; a sustained rate means provisioning is degraded.
Check the run service's `generate-jitconfig` responses and namespace quota headroom, then triage as for [Scale-set provisioning stalled](#scale-set-provisioning-stalled).

### ActionsGatewayScaleSetJobsDeferred

**Ticket.** One or more jobs assigned to a scale set cannot register their runner name (`generate-jitconfig` 409 that neither deleting the stale record nor a fresh suffixed name cleared), so no worker is running them.
The listener holds each one and re-offers it on a backoff, so the run starts by itself as soon as the name is free — but until then it sits queued at GitHub.
Read the job ids off the `RunnerSet`'s `JobProvisionStalled` condition, then free the conflicting runner records per [Scale-Set Job Stranded by a Stale Runner Record](troubleshooting.md#scale-set-job-stranded-by-a-stale-runner-record-runner-name-409).

The alert is scoped to `reason="name_conflict"`.
The other reason the same gauge carries, `reason="ceiling"`, is a set running at the worker concurrency its spec declares — expected backpressure with no action to take, covered by [Scale-Set Jobs Waiting at the Worker Ceiling](troubleshooting.md#scale-set-jobs-waiting-at-the-worker-ceiling-workerceilingreached).

### ActionsGatewayProxyConnectDenied

**Ticket.** The egress proxy is refusing CONNECT requests to destinations off the egress allowlist at a sustained rate — a Server-Side Request Forgery (SSRF) / egress-policy signal.
Every increment is an explicit allowlist denial (sharper than `dial_errors`, which also counts transient failures to *allowed* hosts), with one exception step 1 separates out.

1. Split the refusals by outcome: `sum by (outcome) (rate(actions_gateway_proxy_connects_total{destination="unlisted"}[5m]))`.
   A `dns_error` rate is lookups that timed out or failed in the resolver before the proxy could check the name against its CIDR entries, so check the cluster resolver before treating it as probing.
   A name that does not exist is counted as `denied`, because probing nonexistent names (`metadata.google.internal`) is still probing.
   Only `denied` is the SSRF signal.
2. Identify the denied destinations from the proxy's `CONNECT destination not allowed` warning logs, which record the rejected `host`: `kubectl logs -n <namespace> deploy/<proxy-deployment> | grep "destination not allowed"`.
3. If the destinations are unexpected, treat it as SSRF probing or a compromised workload — inspect the workflow acquiring the affected runner and correlate with `proxy_dial_errors_total`.
4. If a legitimate egress target is missing, add it to the platform-owned egress allowlist rather than to the workflow — see [security-operations.md § Worker egress destinations](security-operations.md#worker-egress-destinations-the-egress-allowlist).

### ActionsGatewayScaleSetCapacityWithheld

**Ticket.** A runner set opted into [`spec.capacityGate`](troubleshooting.md#runnerset-reports-workercapacitydeclined-the-gateway-stopped-claiming-jobs) and the gate is declining work because the cluster cannot place another worker pod of that set's shape.
A declined job is never assigned at all, so there is no rejected delivery to count.
The gate shows up instead as slots removed from the ceiling the set advertises to GitHub, and runs wait in the queue for capacity the set is declining to offer.

The alert requires the set to have been assigned work in the last hour, which is what separates a gate doing its job from one worth a ticket.
An idle gated set whose worker shape stays unplaceable holds a latched `AwaitingProbe` decline indefinitely; that reading is truthful and costs nothing, so on its own it must not raise a ticket.
Under a real withhold the per-window probe job is still assigned, so a set with work waiting keeps `actions_gateway_scaleset_jobs_assigned_total` moving while an idle one does not.

1. Read `actions_gateway_scaleset_advertised_capacity` for what the set is still offering and `actions_gateway_scaleset_capacity_withheld` by `reason` for who took the rest; a `quota` share alongside the `capacity` one means the [ResourceQuota](troubleshooting.md#jobs-failing-due-to-namespace-resourcequota-exhaustion) is binding too.
   The budget dashboard's [Throttled Intake row](observability-dashboards.md#budget-dashboard) plots both as one stack whose total is the declared ceiling, which is the fastest way to see the split.
2. Read the gate's evidence: `max by (namespace, runner_set, reason) (actions_gateway_runnerset_worker_capacity_declined == 1)`.
   `ScaleUpDeclined` is the cluster autoscaler's own refusal, `PodsUnschedulable` is the scheduler's verdict, `PodsNotStarting` is the kubelet's on a pod that bound and then could not pull its image, and `AwaitingProbe` is the latched state that outlives the pod which produced it.
3. Work the reason with [RunnerSet Reports WorkerCapacityDeclined](troubleshooting.md#runnerset-reports-workercapacitydeclined-the-gateway-stopped-claiming-jobs), which maps each one to the node, taint, quota, or image fix that clears it.
   `PodsNotStarting` is the odd one out and the quickest: the cluster placed the pod, so read the pod's own backoff message for the image it cannot pull rather than looking at nodes at all.
4. The one-line rollback, if the gate is wrong about the cluster, is `spec.capacityGate.mode: "Off"`; the same section covers when that is the right call.
   **Quote the `Off`.** YAML reads a bare one as the boolean false, so an unquoted rollback is rejected naming a value you never typed, during an incident, which is the worst time to debug a manifest.

---

## SLO Breach Response

### `pod_creation_latency_seconds p95 > 15s`

1. Check for quota exhaustion: `kubectl describe resourcequota -n <namespace>`.
2. Check for pending pods: `kubectl get pods -n <namespace> | grep Pending`.
3. Describe a pending pod for scheduling events: `kubectl describe pod -n <namespace> <pod>`.
4. If quota is exhausted: raise the platform-owned `ResourceQuota` on the namespace (`kubectl edit resourcequota -n <namespace> <quota-name>`) or wait for running pods to complete.
5. If no schedulable nodes: check node autoscaler or provision capacity.
6. If PriorityClass is missing: create it.
   See [Troubleshooting — Worker Pods Stuck Pending](troubleshooting.md#worker-pods-stuck-pending).

### Scale-set provisioning stalled

A wedge shows up as `scaleset_jobs_assigned_total` climbing while `scaleset_jobs_provisioned_total` stays flat.

1. Confirm the wedge: `scaleset_jobs_assigned_total` is rising but `scaleset_jobs_provisioned_total` is not, for the affected `namespace`/`runner_set`.
2. Check the provision-error rate: `rate(actions_gateway_scaleset_provision_errors_total[5m])`.
   A non-zero rate points at JIT-config mint or pod-create failures — inspect the AGC logs for `generate-jitconfig` errors and worker-pod create rejections.

    ```sh
    kubectl logs -n <namespace> deploy/<gateway>-agc --tail=100
    ```

3. Check the worker-pod `ResourceQuota` (see [Adjusting Tenant Quota](#adjusting-tenant-quota)) and the `WorkerQuotaExceeded` / `WorkersUnschedulable` conditions — a full quota or an unschedulable pod stalls provisioning with no provision *error*.
4. If provision errors are zero and quota is healthy, check the listener session itself: the RunnerSet's `Ready`/`RateLimited`/`Degraded` conditions (`kubectl get runnerset -n <namespace> -o yaml`) surface a rate-limited or unauthorized scale-set session.
   The conditions are a *state* signal that only trips once an episode persists (`RateLimited` after ten minutes), so pair them with the *rate* signal `rate(actions_gateway_message_poll_errors_total[5m])` for the same namespace — a stream of brief 429 or transport episodes throttles polling without ever setting a condition.
5. If the queue is genuinely empty, `scaleset_jobs_assigned_total` will also be flat — the alert only fires when assignment is *active*, so a flat-both state is benign.

---

## Incident Response

For restoring a deleted or corrupted `ActionsGateway` CR, a lost tenant namespace, or a full cluster, see the dedicated [Backup, Restore, and Disaster Recovery](backup-restore.md) guide.
The CR is the source of truth; deleting it cascades to the resources the GMC owns, and re-applying it reconciles them back.

### GitHub App Key Compromise

**Immediate steps (< 5 minutes):**

1. Revoke the compromised private key in the GitHub App settings (Settings → Developer settings → GitHub Apps → `<app>` → Private keys → Revoke).
2. The AGC's token refresh will fail within minutes of revocation; sessions will become invalid.

**Restoration steps:**

3. Generate a new private key from the GitHub App settings page and download the `.pem` file.
4. Create a new Secret with the new key:
   ```sh
   kubectl create secret generic <new-secret-name> \
     --from-literal=appId=<appId> \
     --from-literal=installationId=<installationId> \
     --from-file=privateKey=<path-to-new-key.pem> \
     -n <namespace>
   ```
5. Update the `ActionsGateway` CR to reference the new Secret:
   ```sh
   kubectl patch actionsgateway -n <namespace> <name> \
     --type=merge -p '{"spec":{"credentials":{"githubApp":{"name":"<new-secret-name>"}}}}'
   ```
6. Confirm the AGC Deployment has rolled and the new pod is healthy:
   ```sh
   kubectl rollout status deploy/<gateway>-agc -n <namespace>
   ```
7. Confirm `actions_gateway_token_refresh_errors_total` is no longer incrementing.
8. Delete the old Secret once confirmed healthy, and delete the downloaded `.pem` file from disk (`shred -u <path>` on Linux, `rm -P <path>` on macOS) — the key now lives only in the Kubernetes Secret.

**Scope assessment.** The compromised key could have been used to acquire installation tokens carrying every permission the App holds.
With the [onboarding set](tenant-onboarding.md#0a-create-the-app-web-ui), `Actions: Read and write` plus runner registration (`Self-hosted runners` or `Administration`, read and write), on every repository the installation covers.
That means a holder could have re-run or cancelled workflow runs, and registered or deleted self-hosted runners; a rogue runner registered into a group can take jobs from it.
It could not read repository contents or write code.
Check the self-hosted runner list for runners the gateway did not create, alongside the audit log.
Check GitHub's audit log for unusual API activity from the App installation: Settings → Organizations → `<org>` → Audit log → filter by the App name.

---

### AGC Total Failure

If the AGC pod is destroyed and cannot restart (e.g. node failure without rescheduling, OOM loop):

1. **In-flight jobs** keep running: each runner pulls and completes its own job through its own session with GitHub, so a worker pod does not depend on the AGC.
   Worker pods that finish during the outage stay in place until the AGC returns, because it is their only reaper.
2. **Queued jobs** stay queued at GitHub until the AGC returns, re-creates its listener sessions, and advertises capacity again.
   It also replays any unacknowledged messages; a replayed job that already has a worker pod adopts that pod.
3. **To force restart:**

    ```sh
    kubectl rollout restart deploy/<gateway>-agc -n <namespace>
    ```

4. Monitor `actions_gateway_scaleset_session_open` — it should read `1` for every `runner_set` within a few seconds of the pod starting.

**State that persists:** All `RunnerSet` CRs, Secrets, and Kubernetes resources are durable.
Each worker pod is the restart-safe record of its job, carrying the run identity and reap deadline as annotations, so a restart does not lose which run to recover.

---

### GMC Total Failure

If the GMC pod is unavailable:

1. **Existing tenant gateways continue operating normally.** The GMC is not in the data plane; it only responds to `ActionsGateway` CR changes.
   Provisioned AGCs, proxies, and worker pods are not affected.
2. **New `ActionsGateway` CRs will not be provisioned** until the GMC recovers.
3. **Spec changes to existing `ActionsGateway` CRs will not be reconciled** until the GMC recovers.
4. To restore: `kubectl rollout restart deploy/gmc-controller-manager -n gmc-system`.
5. On recovery, the GMC reconciles all `ActionsGateway` CRs idempotently — it compares desired vs. actual state and only applies changes.
   No resources are duplicated or deleted.

---

## On-Call Handoff Checklist

Before handing off to the next on-call:

- [ ] All `ActionsGateway` conditions `Ready=True` across active tenant namespaces.
- [ ] No sustained `RateLimited` conditions.
- [ ] `scaleset_session_open` = 1 for every active RunnerSet.
- [ ] `token_refresh_errors_total` rate is zero (or below 1/hour).
- [ ] No pods in `CrashLoopBackOff` or `OOMKilled` state.
- [ ] No open incidents or unresolved pages.
- [ ] Any `eviction_retries_exhausted_total` increments from the shift are documented and re-runs are queued.

---

## Reference Links

- [Backup, Restore, and Disaster Recovery](backup-restore.md) — backup posture and recovery procedures for a deleted or corrupted CR
- [Troubleshooting Guide](troubleshooting.md) — symptom → diagnosis → resolution for each failure mode
- [Security Operations](security-operations.md) — abuse-detection alerts and compromise-response playbooks
- [Observability: metrics reference](observability-metrics.md) — full metrics reference
- [Getting Started](../getting-started.md) — initial setup and credential rotation
- [Appendix A — Capacity Targets & SLOs](../design/appendix-a-capacity-slos.md)
- [Appendix E — Capacity Planning](../design/appendix-e-capacity-planning.md)
