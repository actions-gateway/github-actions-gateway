# Node setup for rootless Docker

What the [`rootless-dind`](../../templates/README.md) runner template needs on every node its workers can land on: a seccomp profile, an AppArmor profile, and a device plugin for `/dev/net/tun`.

A cluster admin applies this.
No GAG controller does, for the reason GAG installs no runtime handlers: it changes nodes.

```bash
kubectl apply -k deploy/node-profiles/rootless-dind
```

| File | What it holds |
|---|---|
| `seccomp.json` | [`rootless-buildkit`'s profile](../rootless-buildkit/README.md) plus one system call, `keyctl`, for amd64 and arm64 |
| `apparmor.profile` | `rootless-buildkit`'s profile with the changes [below](#what-this-loosens) |
| `daemonset.yaml` | One pod per node: a privileged init container that installs both profiles, then the unprivileged device plugin |
| `namespace.yaml` | `gag-rootless-dind-nodes`, at Pod Security `privileged`, for this DaemonSet alone |

The profiles go in before the plugin starts, so a node offers the device only once it is ready for a worker.

## Before you apply it

**Pick the nodes.** As shipped it runs on every untainted Linux node.
Patch `nodeSelector` and `tolerations` to the pool your workers use; the [dogfood overlay](../../dogfood-e2e/overlays/rootless-dind/kustomization.yaml) is an example.

**Keep one node in an autoscaled pool**, on most clusters.
[The operator page](../../../docs/operations/runner-template-library.md#a-pool-at-zero-nodes-may-never-start) says why.

**Already running [generic-device-plugin](https://github.com/squat/generic-device-plugin)?** Add the `tun` device to it and remove the container here, because two plugins cannot offer one resource.
The template asks for `devic.es/tun`.

**On a node without AppArmor** the installer skips that profile.
The template must then drop its `appArmorProfile` field too ([how](../../../docs/operations/runner-template-library.md#rootless-dind)).

The installer assumes the kubelet's default root directory, `/var/lib/kubelet`.

LOOSENS
Only the template's `dind` container uses these profiles; the runner container beside it keeps the defaults.

Installing them does not by itself loosen anything.
Any pod on the node can name them, though, and Pod Security `baseline` allows a `Localhost` profile, so limit the DaemonSet to nodes where that is acceptable.

## Updating and removing

Editing a profile changes the generated ConfigMap's name, which rolls the DaemonSet and reinstalls it on every node at once.
A changed AppArmor profile applies to jobs already running under it, so edit it when none are; a changed seccomp profile reaches new containers only.
Deleting the DaemonSet leaves both profiles on the node until it is replaced, and stops new workers being scheduled.
