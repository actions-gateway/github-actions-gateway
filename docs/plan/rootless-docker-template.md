# A rootless Docker template for nodes that cannot run Kata

> **Status: trialled on 2027-01-02, not built.** Rootless Docker passed every check in a replay of the GitHub runner's Docker calls, in a namespace at Pod Security `baseline`, with no privileged container in the pod.
> Building the template is [Q1564](../queue/Q1564.md).
> Nothing here has run on Google Kubernetes Engine (GKE) or under a real GitHub job.

## The gap

A job that uses `container:`, `services:` or `docker run` needs a Docker daemon.
`kata-dind` supplies one behind a VM boundary, but it needs nested virtualization, which [GKE Autopilot, AMD and Arm node families, and most AWS instances do not offer](q727-container-steps.md#what-was-measured).
Those users are left with `privileged-dind`, where a container escape reaches the node as root.

## The recommendation

Ship `rootless-dind`: the official `docker:dind-rootless` image as a sidecar, in a pod with its own user namespace.
Recommend it over `privileged-dind`, and keep `kata-dind` first wherever Kata runs, because a rootless daemon still shares the node's kernel.

Rootless Podman was the starting candidate and came second:

| | Rootless Docker 29.10.2 | Rootless Podman 6.2.1 |
|---|---|---|
| Checks passed | 34 of 34 | 33 of 34 |
| `docker buildx build` | Works | Fails: the client tries to start a BuildKit container, which the pod cannot run |
| `docker build` | Works | Needs `DOCKER_BUILDKIT=0`, Docker's legacy builder |
| Service health checks | Built in | Stay at `starting` without a helper loop, because Podman schedules them through systemd |
| Seccomp, on top of Q1370's `rootless-buildkit` profile | One more call, `keyctl` | Nothing more, with `keyring = false` |

GitHub does not support Podman either ([actions/runner#505](https://github.com/actions/runner/issues/505), open since 2020), so choosing it would mean owning that compatibility.

## What was measured

The trial replayed the Docker calls in `actions/runner` v2.339.1 (`DockerCommandManager.cs`, `ContainerOperationProvider.cs`) from the stock runner image.
It ran on GitHub-hosted Ubuntu 26.04 machines with k3s, and with Ubuntu's own AppArmor policy unloaded except where the table says otherwise.
The checks cover a job container, a Postgres service reached by name and by published port, a Dockerfile action, image builds, a registry that requires a login, and outbound traffic.

| Setup | Result | Run |
|---|---|---|
| Privileged Docker, the control | 32 of 34: fails only the two node-protection checks | [53260221953](https://github.com/actions-gateway/github-actions-gateway/actions/runs/53260221953) |
| Rootless Docker, Kubernetes 1.36.8 and 1.35.12 | 34 of 34 | same |
| Rootless Docker, with Ubuntu's own AppArmor policy loaded | 34 of 34, after two node changes | same |
| Rootless Docker, no `/dev/net/tun` | Daemon does not start | same |
| Rootless Podman, Kubernetes 1.34.13 | Pod refused at `baseline`: `procMount: Unmasked` | [53259882929](https://github.com/actions-gateway/github-actions-gateway/actions/runs/53259882929) |

**The two node-protection checks are the isolation evidence.** The job starts a `--privileged` container, which then writes `kernel.core_pattern` and reads the kernel log.
Both succeed under privileged Docker and both are refused under rootless Docker and Podman.
Two checks are not a security review: a kernel exploit still reaches the node.

## What the pod needs

**Kubernetes 1.35 or later.** Pod Security `baseline` accepts `procMount: Unmasked` from 1.35, and only on a pod with its own user namespace.
GAG's template webhook runs the same upstream checks and gave the same answer: refused without `hostUsers: false`, accepted with it.

| Requirement | Why |
|---|---|
| `hostUsers: false` | It is what lets `baseline` admit the next row. Root in the pod is an unprivileged user on the node. |
| `procMount: Unmasked` on the daemon | Inner containers need their own `/proc`, and their networks need writable network settings. Without it both engines failed. |
| `/dev/net/tun`, from a device plugin | The daemon's outbound network. The trial used [generic-device-plugin](https://github.com/squat/generic-device-plugin). An init container can create the device at `baseline`, but only without `hostUsers: false`. |
| `allowPrivilegeEscalation: true` on the daemon | `newuidmap` is setuid, so the template is not for `restricted` namespaces. |
| `/etc/subuid` and `/etc/subgid` inside 0–65535 | The image maps from 100000, which is outside the pod's own range. The trial used `rootless:1:999` and `rootless:1001:64535`. |
| A data directory below the volume's mount point | `dockerd` changes the mode of its data directory, and the mount point belongs to root. |

Both node profiles start from the ones Q1370 adds for `rootless-buildkit`.

- **Seccomp:** add `keyctl`.
  Without it `runc` fails with `unable to join session keyring`.
- **AppArmor:** allow `userns`, `signal` and `ptrace`; allow writes under `/proc/sys/net`; allow opening and executing files with no path, such as namespace files and in-memory binaries; and drop the rule that denies writes under `/sys` outside `/sys/fs`.
  Restoring the `/proc/sys` rule alone, or removing `signal` and `ptrace` together, breaks it.
  The other changes were made together, so which of them are needed is not isolated.

**Ubuntu nodes need two more changes.** Ubuntu ships AppArmor profiles keyed by program path, and they apply inside containers.
The trial loaded a profile that lets `/usr/local/bin/rootlesskit` create user namespaces, and removed the host's `pasta` profile.
Docker does not use `pasta`, so the removal is probably needed for Podman alone; that was not tested.

## Limits to document

- **`kind` does not work.** It stops at `running kind with rootless provider requires setting systemd property "Delegate=yes"`, because the pod controls no cgroup.
  `kind` jobs stay on `kata-dind`.
- **Per-container resource limits are ignored.** `docker run --memory 64m` is accepted and the container reads `memory.max` as `max`.
- **Running out of memory takes down the whole engine.** The sidecar's own limit holds, and reaching it kills the daemon and every container beside the greedy one, not just that one.
  With a 3Gi limit, a container that kept allocating ended the engine as `OOMKilled`, exit 137 ([run 53261007452](https://github.com/actions-gateway/github-actions-gateway/actions/runs/53261007452)).
  Kubernetes restarts the sidecar, but the job's containers are gone.
  Privileged Docker in the same run let a container take 8 GB under the same 3Gi limit, so this is a stricter bound as well as a harsher failure.
- **Files a job container writes belong to user 1000**, not to the runner's user 1001.

## What is still open

1. **GKE.** The profiles, user namespaces and the device plugin need a run on both node images, Container-Optimized OS and Ubuntu.
2. **A real GitHub job** with `container:` and `services:`, which the [library gate](../../deploy/templates/README.md#what-may-ship-here) requires on every release candidate.
3. **The device plugin.** Ship one, or list it as a prerequisite the way the Kata entries list their runtime.
4. **Autopilot.** Whether it admits the profile installer and the device plugin is unchecked.

## Reproducing it

The harness is on the throwaway branch `claude/podman-trial`: [the pod generator](https://github.com/actions-gateway/github-actions-gateway/blob/9c8d6fc889032b3f70700c4de9bd4e5fd0c2c95f/probe/gen.py), [the replayed calls](https://github.com/actions-gateway/github-actions-gateway/blob/9c8d6fc889032b3f70700c4de9bd4e5fd0c2c95f/probe/calls.sh) and [the workflow](https://github.com/actions-gateway/github-actions-gateway/blob/9c8d6fc889032b3f70700c4de9bd4e5fd0c2c95f/.github/workflows/podman-trial.yml), which also writes the profiles.
Keep the branch until Q1564 closes.
