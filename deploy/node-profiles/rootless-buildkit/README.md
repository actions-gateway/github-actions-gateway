# Node profiles for rootless BuildKit

The seccomp and AppArmor profiles the [`rootless-buildkit`](../../templates/README.md) runner template needs on every node its workers can land on, and a DaemonSet that installs them.

A cluster admin applies this.
No GAG controller does, for the reason GAG installs no runtime handlers: it changes nodes.

```bash
kubectl apply -k deploy/node-profiles/rootless-buildkit
```

| File | What it holds |
|---|---|
| `seccomp.json` | containerd v2.3.1's default seccomp profile plus seven system calls, for amd64 and arm64 |
| `apparmor.profile` | containerd v2.3.1's default AppArmor profile with `deny mount` replaced by `mount` and `pivot_root`, and a broader `unix` rule |
| `daemonset.yaml` | The installer: one privileged init container per node, then an idle unprivileged one |
| `namespace.yaml` | `gag-node-profiles`, at Pod Security `privileged`, for the installer alone |

## Before you apply it

**Pick the nodes.** As shipped it runs on every untainted Linux node.
Patch `nodeSelector` and `tolerations` to the pool your workers use; the [dogfood overlay](../../dogfood-e2e/overlays/rootless-buildkit/kustomization.yaml) is an example.

**Already running a profile manager?** Load the two files through it instead and skip the DaemonSet.
The template looks for the seccomp file at `gag/rootless-buildkit.json` under the kubelet's `seccomp` directory, and for an AppArmor profile named `gag-rootless-buildkit`.
The installer assumes the kubelet's default root directory, `/var/lib/kubelet`.

**On a node without AppArmor** the installer skips that half.
The template must then drop its `appArmorProfile` field too, or the kubelet rejects the worker pod ([how](../../../docs/operations/runner-template-library.md#rootless-buildkit)).

## What the profiles loosen

The seven calls are `clone`, `unshare`, `setns`, `mount`, `umount2`, `pivot_root` and `sethostname`.
Each one is needed: a build fails with any one of them removed (measured on kind, 2027-01-01; for `clone`, the failing case is the `RuntimeDefault` profile itself).

Together they let the container create a user namespace and mount inside it.
That exposes kernel code an ordinary container cannot reach, and that code has had privilege-escalation bugs.
A build that exploits one reaches the node, so this is a weaker boundary than `plain`, and a much stronger one than a privileged Docker daemon.

**Two more AppArmor rules are weaker than containerd's.**

- **`unix` is unrestricted.** containerd imports AppArmor's `abstractions/base`, which limits who a container may talk to over unix sockets.
  This profile allows every peer, so that it compiles on nodes without the abstractions installed.
- **The `/proc` and `/sys` write denials can probably be sidestepped.** They match on path, and a build that may mount can bind those trees somewhere else.
  This is reasoned from how AppArmor matches paths, not tested.
  File ownership and the runtime's own read-only and masked mounts still apply.

Only the `buildkitd` container uses these profiles; the runner container beside it keeps the defaults.

Installing them does not by itself loosen anything.
Any pod on the node can name them, though, and Pod Security `baseline` allows a `Localhost` profile, so limit the DaemonSet to nodes where that is acceptable.

## Updating and removing

Editing a profile changes the generated ConfigMap's name, which rolls the DaemonSet and reinstalls it on every node at once.
A changed AppArmor profile applies to builds already running under it, so edit it when no builds are running; a changed seccomp profile reaches new containers only.
Deleting the DaemonSet leaves both profiles on the node until it is replaced.
An AppArmor profile is also lost on reboot; the init container reloads it when the pod restarts.
