# AppArmor profile for the buildkitd container of deploy/templates/rootless-buildkit.
#
# containerd v2.3.1's default container profile (contrib/apparmor/template.go)
# with two changes. `deny mount` became `mount` and `pivot_root`. `unix` replaces
# its abstractions/base import, so the file compiles on a node without the
# abstractions installed; it is broader than the import, allowing every peer.
@{PROC}=/proc/

profile gag-rootless-buildkit flags=(attach_disconnected,mediate_deleted) {
  unix,
  network,
  capability,
  file,
  umount,

  # The changed rule.
  mount,
  pivot_root,

  signal (receive) peer=unconfined,
  signal (receive) peer=runc,
  signal (receive) peer=crun,
  signal (send,receive) peer=gag-rootless-buildkit,

  deny @{PROC}/* w,
  deny @{PROC}/{[^1-9/],[^1-9/][^0-9/],[^1-9s/][^0-9y/][^0-9s/],[^1-9/][^0-9/][^0-9/][^0-9/]*}/** w,
  deny @{PROC}/sys/[^k]** w,
  deny @{PROC}/sys/kernel/{?,??,[^s][^h][^m]**} w,
  deny @{PROC}/sysrq-trigger rwklx,
  deny @{PROC}/kcore rwklx,

  deny /sys/[^f]*/** wklx,
  deny /sys/f[^s]*/** wklx,
  deny /sys/fs/[^c]*/** wklx,
  deny /sys/fs/c[^g]*/** wklx,
  deny /sys/fs/cg[^r]*/** wklx,
  deny /sys/firmware/** rwklx,
  deny /sys/devices/virtual/powercap/** rwklx,
  deny /sys/kernel/security/** rwklx,

  ptrace (trace,tracedby,read,readby) peer=gag-rootless-buildkit,
}
