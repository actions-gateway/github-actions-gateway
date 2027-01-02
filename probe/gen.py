"""Render one trial pod. usage: gen.py VARIANT"""
import sys, json
V = sys.argv[1]
eng = "podman" if V.startswith("pm") else "docker"
userns, mknod, plugin = "-userns" in V, "-mknod" in V, "-tun" in V
priv = V == "ctl-privileged"
RUNNER = "ghcr.io/actions/actions-runner:2.339.1"
sec = {"runAsUser": 1000, "runAsGroup": 1000, "runAsNonRoot": True, "allowPrivilegeEscalation": True}
if "-default" in V:
    sec["seccompProfile"] = {"type": "RuntimeDefault"}
else:
    prof = "gag-plus.json" if "-plus" in V and "-sgag" not in V else "gag.json"
    sec["seccompProfile"] = {"type": "Localhost", "localhostProfile": prof}
    sec["appArmorProfile"] = {"type": "Localhost", "localhostProfile": "gag-nosys" if "-nosys" in V else "gag-nosig" if "-nosig" in V else "gag-plus" if "-plus" in V else "gag-rootless-buildkit"}
if "-skey" in V: sec["seccompProfile"] = {"type": "Localhost", "localhostProfile": "gag-key.json"}
if "-sdef" in V: sec["seccompProfile"] = {"type": "RuntimeDefault"}
if userns: sec["procMount"] = "Unmasked"
mounts = [{"name": "work", "mountPath": "/home/runner/_work"}, {"name": "ext", "mountPath": "/home/runner/externals"}]
conf = """[containers]
cgroups = "disabled"
cgroupns = "host"
log_driver = "k8s-file"
keyring = false
default_sysctls = []
%s
[engine]
cgroup_manager = "cgroupfs"
events_logger = "file"
runtime = "crun"
""" % ("" if userns else 'volumes = ["/proc:/proc"]')
if priv:
    side = {"name": "engine", "image": "docker:29-dind", "env": [{"name": "DOCKER_TLS_CERTDIR", "value": ""}],
            "args": ["--host=unix:///var/run/docker.sock", "--host=unix:///sock/docker.sock", "--group=1001"]}
    sec = {"privileged": True}; mounts.append({"name": "sock", "mountPath": "/sock"})
elif eng == "docker":
    side = {"name": "engine", "image": "docker:29-dind-rootless", "env": [{"name": "DOCKER_TLS_CERTDIR", "value": ""}],
            "command": ["sh", "-c", "(until [ -S /sock/docker.sock ]; do sleep 1; done; chmod 666 /sock/docker.sock) & exec dockerd-entrypoint.sh --data-root=/home/rootless/store/docker --host=unix:///var/run/docker.sock --host=unix:///sock/docker.sock"]}
    mounts += [{"name": "sock", "mountPath": "/sock"}, {"name": "store", "mountPath": "/home/rootless/store"}, {"name": "subid", "mountPath": "/etc/subuid", "subPath": "s"}, {"name": "subid", "mountPath": "/etc/subgid", "subPath": "s"}]
else:
    side = {"name": "engine", "image": "quay.io/podman/stable",
            "env": [{"name": "CONTAINERS_CONF", "value": "/tmp/c.conf"}, {"name": "CONTAINERS_STORAGE_CONF", "value": "/tmp/s.conf"}, {"name": "CONF", "value": conf}, {"name": "XDG_RUNTIME_DIR", "value": "/tmp/xdg"}, {"name": "HOME", "value": "/home/podman"}],
            "command": ["bash", "-c", """printf %s "$CONF" > /tmp/c.conf; mkdir -p -m 700 /tmp/xdg ~/.config/containers
printf '[[registry]]\nlocation="localhost:5000"\ninsecure=true\n' > ~/.config/containers/registries.conf.d.conf
printf '[storage]\ndriver="overlay"\n' > /tmp/s.conf; mkdir -p ~/.config/containers/registries.conf.d; mv ~/.config/containers/registries.conf.d.conf ~/.config/containers/registries.conf.d/local.conf
podman info 2>&1 | grep -iE 'version|graphDriverName|rootless|networkBackend|executable'
(until [ -S /var/run/docker.sock ]; do sleep 1; done; chmod 666 /var/run/docker.sock) & (while sleep 1; do for c in $(podman ps -q --filter health=starting; podman ps -q --filter health=healthy); do podman healthcheck run $c; done; done) >/dev/null 2>&1 & exec podman system service --time=0 unix:///var/run/docker.sock"""]}
    mounts += [{"name": "sock", "mountPath": "/var/run"}, {"name": "store", "mountPath": "/home/podman/.local/share/containers"}]
side.update(restartPolicy="Always", securityContext=sec)
init = [{"name": "externals", "image": RUNNER, "command": ["sh", "-c", "cp -R /home/runner/externals/. /x/"], "securityContext": {"runAsUser": 1001},
         "volumeMounts": [{"name": "ext", "mountPath": "/x"}]}]
if mknod:
    init.append({"name": "tun", "image": "busybox", "command": ["sh", "-c", "mknod /n/tun c 10 200 && chmod 666 /n/tun && ls -l /n"],
                 "securityContext": {"runAsUser": 0}, "volumeMounts": [{"name": "net", "mountPath": "/n"}]})
    mounts.append({"name": "net", "mountPath": "/dev/net"})
side["resources"] = {"limits": {"memory": "3Gi", **({"devic.es/tun": "1"} if plugin else {})}}
side["volumeMounts"] = mounts
spec = {"automountServiceAccountToken": False, "restartPolicy": "Never", "securityContext": {"fsGroup": 1000},
        "initContainers": init + [side],
        "containers": [{"name": "runner", "image": RUNNER, "command": ["sleep", "infinity"], "env": [{"name": "DOCKER_HOST", "value": "unix:///sock/docker.sock"}] + ([{"name": "DOCKER_BUILDKIT", "value": "0"}] if eng == "podman" else []),
                        "securityContext": {"runAsUser": 1001, "runAsNonRoot": True},
                        "volumeMounts": [{"name": "work", "mountPath": "/home/runner/_work"}, {"name": "ext", "mountPath": "/home/runner/externals"}, {"name": "sock", "mountPath": "/sock"}]}],
        "volumes": [{"name": n, "emptyDir": {}} for n in ("work", "ext", "sock", "store", "net")] + [{"name": "subid", "configMap": {"name": "subid"}}]}
if userns: spec["hostUsers"] = False
json.dump({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "trial"}, "spec": spec}, sys.stdout, indent=1)
