#!/usr/bin/env bash
curl -fsSL -o /tmp/kind https://github.com/kubernetes-sigs/kind/releases/latest/download/kind-linux-amd64 && chmod +x /tmp/kind && /tmp/kind version
timeout 240 /tmp/kind create cluster --wait 120s > /tmp/k.log 2>&1; echo "KIND rc=$?"; tail -12 /tmp/k.log | cut -c1-300; timeout 60 /tmp/kind delete cluster
docker run -d --name bystander alpine:3.22 sleep 600
timeout 60 docker run --rm alpine:3.22 sh -c 'tail -c 6G /dev/zero >/dev/null'; echo "OOM rc=$?"
sleep 5; echo "ENGINE after oom: $(docker info --format '{{.ServerVersion}}' 2>&1 | tail -1)"; echo "BYSTANDER: $(docker ps --filter name=bystander --format '{{.Status}}' 2>&1 | tail -1)"
