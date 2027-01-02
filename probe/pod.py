"""Turn a shipped ClusterRunnerTemplate into a Pod the way the AGC would at baseline. usage: pod.py TEMPLATE"""
import json, sys, yaml
t = yaml.safe_load(open(sys.argv[2]))
s = t["spec"]["podTemplate"]["spec"]
r = next(c for c in s["containers"] if c["name"] == "runner")
r["image"] = "ghcr.io/actions/actions-runner:2.339.1@sha256:c42d2486c3e48af611257202bf1616cceaa916d5b56d5a1c84a5a138d206e84f"
r["command"] = ["sleep", "infinity"]
s["restartPolicy"] = "Never"
s["automountServiceAccountToken"] = False
if sys.argv[1] == "rootless-dind":
    sc = s.setdefault("securityContext", {})
    sc.setdefault("runAsNonRoot", True)
    sc.setdefault("runAsUser", 1001)
    sc.setdefault("seccompProfile", {"type": "RuntimeDefault"})
    d = next(c for c in s["initContainers"] if c["name"] == "dind")
    d["volumeMounts"].append({"name": "cfg", "mountPath": "/home/rootless/.config/docker/daemon.json", "subPath": "daemon.json", "readOnly": True})
    s["volumes"].append({"name": "cfg", "configMap": {"name": "cfg"}})
for c in s["initContainers"] + s["containers"]:
    c.get("resources", {}).get("requests", {}).pop("cpu", None)
if sys.argv[1] == "kata-dind":  # sized for a hosted runner, and its loop-device StorageClass
    d = next(c for c in s["initContainers"] if c["name"] == "dind")
    d["resources"]["limits"] = {"cpu": "2", "memory": "5Gi"}; r["resources"]["limits"] = {"cpu": "1", "memory": "2Gi"}
    for c in (d, r): c["resources"]["requests"] = {"memory": "1Gi"}
    next(v for v in s["volumes"] if v["name"] == "docker-blk")["ephemeral"]["volumeClaimTemplate"]["spec"]["storageClassName"] = "blk"
json.dump({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "trial"}, "spec": s}, sys.stdout, indent=1)
