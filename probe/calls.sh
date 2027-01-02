#!/usr/bin/env bash
# Replays the docker calls actions/runner v2.339.1 makes (DockerCommandManager.cs,
# ContainerOperationProvider.cs), from the stock runner image.
set -uo pipefail
L=probe1; NET=github_network_$L; W=/home/runner/_work; X=/home/runner/externals
pass=0; fail=0
t() { local n=$1 out rc; shift; out=$(timeout 150 bash -c "$*" 2>&1 </dev/null); rc=$?
  if ((rc == 0)); then pass=$((pass+1)); echo "PASS $n | $(tail -1 <<<"$out" | cut -c1-140)"; else fail=$((fail+1)); echo "FAIL $n rc=$rc"; tail -5 <<<"$out" | cut -c1-400 | sed 's/^/     /'; fi; }
mkdir -p $W/r/r $W/_temp $W/_actions $W/_tool $W/_temp/_github_home $W/_temp/_github_workflow; echo from-runner >$W/r/r/file
export L NET W X
M="-v /var/run/docker.sock:/var/run/docker.sock -v $W:/__w -v $X:/__e:ro -v $W/_temp:/__w/_temp -v $W/_actions:/__w/_actions -v $W/_tool:/__w/_tool -v $W/_temp/_github_home:/github/home -v $W/_temp/_github_workflow:/github/workflow"; export M
t version 's=$(docker version --format "{{.Server.APIVersion}}"); c=$(docker version --format "{{.Client.APIVersion}}"); echo "server=$s client=$c"; [[ $(printf "%s\n1.35\n" $s | sort -V | head -1) == 1.35 ]]'
t no-tcp-listener '! (exec 3<>/dev/tcp/127.0.0.1/2375) && ! (exec 3<>/dev/tcp/$(hostname -i)/2375)'
t runner-default-profiles 'grep -q "^Seccomp:.*2" /proc/self/status && ! grep -q gag- /proc/self/attr/current && cat /proc/self/attr/current'
t cluster-dns 'docker run --rm alpine:3.22 nslookup kubernetes.default.svc.cluster.local'
t mirror-used 'docker pull -q busybox:1.37 && curl -sf http://mirror.t.svc.cluster.local:5000/v2/_catalog | grep library/busybox'
t ps 'docker ps --all --quiet --no-trunc --filter "label=$L"'
t network-prune 'docker network prune --force --filter "label=$L"'
t pull 'docker pull -q postgres:17-alpine && docker pull -q node:22-bookworm-slim && docker pull -q alpine:3.22'
t run-plain 'docker run --rm alpine:3.22 echo plain-ok'
t run-proc 'docker run --rm alpine:3.22 sh -c "echo pid=\$\$; ps | wc -l"'
t run-egress 'docker run --rm alpine:3.22 wget -q -O /dev/null https://example.com && echo egress-ok'
t network-create 'docker network create --label $L $NET'
t svc-create 'docker create --name pg --label $L --network $NET --network-alias postgres -p 5432:5432 --health-cmd "pg_isready -U postgres" --health-interval 2s --health-timeout 5s --health-retries 10 -e "POSTGRES_PASSWORD=x" -e GITHUB_ACTIONS=true -e CI=true postgres:17-alpine'
t svc-start 'docker start pg'
t svc-healthy 'for i in $(seq 40); do s=$(docker inspect --format="{{if .Config.Healthcheck}}{{print .State.Health.Status}}{{end}}" pg); [[ $s == healthy ]] && { echo "healthy after $i"; exit 0; }; sleep 1; done; echo "stuck: $s"; exit 1'
t svc-port 'docker port pg'
t svc-from-runner 'for i in $(seq 20); do (exec 3<>/dev/tcp/127.0.0.1/5432) && exit 0; sleep 1; done; exit 1'
t job-create 'docker create --name job --label $L --workdir /__w/r/r --network $NET -e "HOME=/github/home" -e GITHUB_ACTIONS=true -e CI=true '"$M"' --entrypoint "tail" node:22-bookworm-slim "-f" "/dev/null"'
t job-start 'docker start job && docker ps --all --filter id=$(docker inspect -f "{{.Id}}" job) --filter status=running --no-trunc --format "{{.ID}} {{.Status}}" | grep .'
t job-exec-node 'docker exec -i -e CI=true --workdir /__w/r/r job /__e/$(ls $X | grep -E "^node[0-9]+$" | tail -1)/bin/node -e "console.log(require(\"fs\").readFileSync(\"file\",\"utf8\").trim())"'
t job-write 'docker exec job sh -c "echo from-job > /__w/r/r/job && mkdir -p /github/home/x && id -u" && cat $W/r/r/job && ls -ln $W/r/r/job'
t job-reaches-svc 'docker exec job node -e "require(\"net\").connect(5432,\"postgres\").on(\"connect\",()=>{console.log(\"alias-ok\");process.exit(0)}).on(\"error\",e=>{console.log(e.message);process.exit(1)})"'
t job-egress 'docker exec job node -e "fetch(\"https://example.com\").then(r=>{console.log(r.status);process.exit(r.status?0:1)}).catch(e=>{console.log(e.cause);process.exit(1)})"'
t job-socket 'docker exec job sh -c "test -S /var/run/docker.sock" && docker exec job node -e "require(\"http\").get({socketPath:\"/var/run/docker.sock\",path:\"/_ping\"},r=>{console.log(r.statusCode);process.exit(0)}).on(\"error\",e=>{console.log(e.message);process.exit(1)})"'
mkdir -p $W/_actions/a; printf 'FROM alpine:3.22\nRUN wget -q -O /dev/null https://example.com && adduser -D u\nRUN chown -R u /home/u\nENTRYPOINT ["sh","-c","cat file; echo r >> $GITHUB_OUTPUT"]\n' >$W/_actions/a/Dockerfile
t action-build 'docker build -t $L:act -f "$W/_actions/a/Dockerfile" "$W/_actions/a"'
t action-run 'docker run --name act --label $L --workdir /github/workspace --rm -e "GITHUB_OUTPUT=/github/workflow/out" --network $NET -v /var/run/docker.sock:/var/run/docker.sock -v $W/_temp/_github_workflow:/github/workflow -v $W/r/r:/github/workspace $L:act && cat $W/_temp/_github_workflow/out'
t buildx 'docker buildx build --load -t $L:bx "$W/_actions/a"'
t registry-up 'mkdir -p $W/_temp/auth && docker run --rm --entrypoint htpasswd httpd:2-alpine -Bbn u trialpw > $W/_temp/auth/h && docker run -d --name reg -p 5000:5000 -v $W/_temp/auth:/auth -e REGISTRY_AUTH=htpasswd -e REGISTRY_AUTH_HTPASSWD_REALM=r -e REGISTRY_AUTH_HTPASSWD_PATH=/auth/h registry:3 && sleep 4'
t registry-login 'mkdir -p $W/_temp/cfg && echo trialpw | docker --config $W/_temp/cfg login localhost:5000 -u u --password-stdin'
t registry-push 'docker tag alpine:3.22 localhost:5000/p:1 && docker --config $W/_temp/cfg push localhost:5000/p:1 && docker rmi localhost:5000/p:1'
t registry-anon-refused '! docker pull localhost:5000/p:1'
t registry-pull 'docker --config $W/_temp/cfg pull localhost:5000/p:1'
t service-restart-port 'docker run -d --name web -p 18080:80 httpd:2-alpine && sleep 2 && (exec 3<>/dev/tcp/127.0.0.1/18080) && docker rm -f web'
t node-sysctl-protected '! docker run --rm --privileged alpine:3.22 sh -c "cat /proc/sys/kernel/core_pattern > /tmp/c && cat /tmp/c > /proc/sys/kernel/core_pattern"'
t node-dmesg-protected '! docker run --rm --privileged alpine:3.22 dmesg'
t logs 'docker logs --details pg 2>&1 | tail -1'
t memory-limit 'docker run --rm --memory 64m alpine:3.22 cat /sys/fs/cgroup/memory.max'
t cleanup 'docker rm --force job pg && docker network rm $NET'
echo "INFO uid_map in container:"; docker run --rm alpine:3.22 </dev/null sh -c 'cat /proc/self/uid_map; grep -E "Seccomp:|CapEff" /proc/self/status' 2>&1 | sed 's/^/     /'
echo "RESULT pass=$pass fail=$fail"
