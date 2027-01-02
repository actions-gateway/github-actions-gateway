#!/usr/bin/env bash
docker run -d --name bystander alpine:3.22 sleep 600
timeout 90 docker run --rm node:22-bookworm-slim node -e 'const a=[];for(let i=0;i<80;i++){a.push(Buffer.alloc(1e8,1))};console.log("ALLOCATED 8GB, no limit hit")'; echo "OOM rc=$?"
sleep 5; echo "ENGINE after oom: $(docker info --format '{{.ServerVersion}}' 2>&1 | tail -1)"; echo "BYSTANDER: $(docker ps --filter name=bystander --format '{{.Status}}' 2>&1 | tail -1)"
