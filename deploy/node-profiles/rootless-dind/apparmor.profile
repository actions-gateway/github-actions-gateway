# AppArmor profile for the dind container of deploy/templates/rootless-dind.
#
# ../rootless-buildkit/apparmor.profile without its rule against writing
# /proc/sys outside /proc/sys/kernel: a container runtime sets network settings
# there for each container it starts.
@{PROC}=/proc/

profile gag-rootless-dind flags=(attach_disconnected,mediate_deleted) {
  unix,
  network,
  capability,
  file,
  umount,
  mount,
  pivot_root,

  signal (receive) peer=unconfined,
  signal (receive) peer=runc,
  signal (receive) peer=crun,
  # The kernel labels processes in the nested user namespace
  # "gag-rootless-dind//&<another profile>".
  signal (send,receive) peer="gag-rootless-dind{,//&**}",

  deny @{PROC}/* w,
  deny @{PROC}/{[^1-9/],[^1-9/][^0-9/],[^1-9s/][^0-9y/][^0-9s/],[^1-9/][^0-9/][^0-9/][^0-9/]*}/** w,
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

  ptrace (trace,tracedby,read,readby) peer="gag-rootless-dind{,//&**}",
}
