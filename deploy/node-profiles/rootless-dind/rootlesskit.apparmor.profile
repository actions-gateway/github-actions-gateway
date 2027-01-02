# Lets rootlesskit, which starts the rootless daemon, use the capabilities of the
# user namespace it creates. Loaded only on nodes that restrict them (Ubuntu).
abi <abi/4.0>,

profile gag-rootlesskit /usr/local/bin/rootlesskit flags=(unconfined) {
  userns,
}
