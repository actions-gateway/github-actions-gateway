# The oom-reporter on dogfood

The dogfood cluster runs the [oom-reporter](../../docs/operations/oom-reporter.md) chart, so that an out-of-memory kill of one of this repository's own CI jobs is named by the limit that ran out.
Every reading of the reporter before this was a probe built to be killed.

**This is a dogfood config, not a shipped product install.** It hardcodes the dogfood tenant's namespace and node pools.

## How it gets there

`scripts/dogfood/setup.sh` installs it, and every release gate runs that script, so a rebuilt cluster gets it back and each gate converges it to these values.
A release installed by hand and not in `setup.sh` survives a gate, which scales the pools to zero and uninstalls nothing, but not a rebuild.

To install or repair it alone:

```bash
PROJECT=actions-gateway-dogfood CLUSTER=gag-dogfood ZONE=us-east1-b \
  scripts/dogfood/ops.sh oom-reporter-install
```

With nodes up, the install waits for every pod and takes a failed change back.
At rest the cluster has no nodes, so it applies the objects and returns: the agents and the controller start with the next scale-up.
A failed install fails `setup.sh`, and so the gate's deploy.

The chart version and the image digest are pinned in [`scripts/dogfood/lib/oom-reporter.sh`](../../scripts/dogfood/lib/oom-reporter.sh), at a published release, and move by hand.

## The values, and why

| Value | Why |
|---|---|
| `namespaces: [gag-dogfood]` | The standing tenant, where CI jobs run. The chart's condition guard then covers it, so the gateway's `oomRetryPolicy: Auto` resolves to `UseReportedLimit`: a kill above the runner's own limit is neither raised nor re-run. The e2e tenant is left out, so the gate's e2e legs run as on a cluster with no reporter. |
| `kernelLog.enabled: true` | The kernel's own line for each kill, beside the counters. It adds a uid 0 container with `CAP_SYSLOG` to each agent pod. |
| `controller.placement: Taints` | The default needs a `node-restriction.kubernetes.io/` label on a node, and every node here is replaced at each start, while a kubelet may not be given that label. The pools that run jobs (`workers`, `workers-od`, `e2e`) each carry a taint the controller does not tolerate, so it lands on `default-pool`. |
| `agent.affinity`, to `default-pool`, `workers`, `workers-od` | Keeps the agent off the `e2e` pool, whose tenant is not covered and whose nodes the release gate measures. |

The first three are what the dogfood reading of 2026-12-07 ran, less its probe namespace; the affinity is new and has not run.

## Is it running

```bash
CTX=gke_actions-gateway-dogfood_us-east1-b_gag-dogfood
helm --kube-context "$CTX" list -n oom-reporter
kubectl --context "$CTX" get pods -n oom-reporter -o wide
kubectl --context "$CTX" get validatingadmissionpolicy,validatingadmissionpolicybinding \
  -l app.kubernetes.io/instance=oom-reporter
kubectl --context "$CTX" get actionsgateway dogfood -n gag-dogfood \
  -o jsonpath='{.status.oomRetryPolicy}'
```

A release that reads `deployed` with no pods is installed and not running, which is the state at rest.
`status.oomRetryPolicy` changes only while the GMC runs.

## Reading the kills later

A pod's condition goes with the pod, and an Event leaves the cluster after an hour.
What stays is Cloud Logging, which keeps 30 days on this project (the `_Default` bucket, read 2026-12-13) and is written whether or not anyone is watching.
Each kill the reporter names leaves three records there:

| Record | Written by | Holds |
|---|---|---|
| An `OOM<reason>` Event on the pod | The reporter | The limit, as the Event's reason |
| A `scale-set job failed with a platform fault` line, `cause: oom` | The AGC | The run, the job, and the pod's conditions with the reporter's reason |
| A `PlatformFaultOnFailedJob` Event, and `EvictionRerunWithheld` where no re-run was made | The AGC | The run, the job and the limit in words |

The AGC's failure ledger, the `scaleset-failures-ci` ConfigMap, also holds each failed job with its workflow and its pod's conditions, for 7 days.
No metric carries the limit a kill named.

Count kills by reason:

```bash
gcloud logging read 'resource.labels.cluster_name="gag-dogfood"
  AND logName:"logs/events"
  AND jsonPayload.involvedObject.namespace="gag-dogfood"
  AND jsonPayload.reason:"OOM"' \
  --project actions-gateway-dogfood --freshness=30d --limit 1000 \
  --format='value(jsonPayload.reason)' | sort | uniq -c
```

The namespace filter drops the kubelet's own `OOMKilling` Events, which are on Nodes.

List each killed job with its run:

```bash
gcloud logging read 'resource.type="k8s_container"
  AND resource.labels.cluster_name="gag-dogfood"
  AND resource.labels.namespace_name="gag-dogfood"
  AND resource.labels.container_name="agc"
  AND jsonPayload.msg="scale-set job failed with a platform fault"
  AND jsonPayload.cause="oom"' \
  --project actions-gateway-dogfood --freshness=30d --limit 1000 \
  --format='value(timestamp,jsonPayload.runID,jsonPayload.job,jsonPayload.faults)'
```

Tell a real job from a probe by its run's workflow, looked up by the run ID in the second column:

```bash
gh run view <run-id> --repo actions-gateway/github-actions-gateway \
  --json workflowName,event,headBranch
```

A probe's workflow is named for its backlog row, such as `q1436-q1394-probe`; anything else is a job nobody built to be killed.

Run on 2026-12-13, the first command read `4 OOMContainerLimit` and `1 OOMPodsLimit`, and the second listed those five on three runs of `q1436-q1394-probe`, with three earlier kills from before the reporter that name no limit.

Dogfood runs jobs only while a gate or `scripts/dogfood/start.sh` has routed CI to it, so kills of real jobs come from those windows alone.
A reading that looks back past 30 days finds nothing ([Q1480](../../docs/queue/Q1480.md)).
