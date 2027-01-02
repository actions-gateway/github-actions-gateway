#!/usr/bin/env bash
#
# Unit tests for scripts/ci/check-template-library.sh. Every rule is asserted in
# both directions: a fixture that breaks it must go red, and the sound fixture
# must stay green. Two cases beyond the obvious:
#
#   - the RunnerSet strategic-merge patch carries `templateRef.kind:
#     ClusterRunnerTemplate` as a nested VALUE, which a naive search for that
#     string flags as a strategic merge against the template. That false
#     positive would make the correct overlay unfixable.
#   - a JSON 6902 `op: replace` on a whole list passes rule 5 and still destroys
#     the base. Only the render comparison catches it.
#
# Runs under `make check` (via `make scripts-test`) and the CI shellcheck job.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"
cd "$REPO_ROOT"

GATE="$REPO_ROOT/scripts/ci/check-template-library.sh"
FIXTURE_ROOT="$REPO_ROOT/tmp/check-template-library-test.$$"
trap 'rm -rf "$FIXTURE_ROOT"' EXIT INT TERM

fails=0
ok() { printf 'ok   %-46s %s\n' "$1" "$2"; }
bad() {
	printf 'FAIL %-46s %s\n' "$1" "$2" >&2
	fails=$((fails + 1))
}

# build_fixture DIR — a minimally sound library + overlays tree: two exercised
# entries, one inert entry, two selectable overlays. Every red case below is this
# tree with exactly one thing broken.
build_fixture() {
	local root="$1"
	rm -rf "$root"
	mkdir -p "$root/templates/plain" "$root/templates/kata-dind" \
		"$root/templates/privileged-dind" \
		"$root/overlays/kata" "$root/overlays/dind"

	local entry
	for entry in plain kata-dind privileged-dind; do
		cat >"$root/templates/$entry/kustomization.yaml" <<-EOF
			apiVersion: kustomize.config.k8s.io/v1beta1
			kind: Kustomization
			resources:
			  - template.yaml
		EOF
		cat >"$root/templates/$entry/template.yaml" <<-EOF
			apiVersion: actions-gateway.com/v2beta1
			kind: ClusterRunnerTemplate
			metadata:
			  name: $entry
			spec:
			  # No workerImage, as the shipped library entries have none: the AGC
			  # gap-fills its default. The overlay patch below replaces that
			  # absent member, which kustomize creates rather than rejecting, so
			  # this fixture exercises the shape the real overlays depend on
			  # instead of asserting it holds.
			  podTemplate:
			    spec:
			      initContainers:
			        - name: dind
			          image: docker:28-dind
			          restartPolicy: Always
			      containers:
			        - name: runner
		EOF
	done

	cat >"$root/README.md" <<-'EOF'
		# fixture library
		Entries: plain, kata-dind, privileged-dind.
	EOF

	local overlay tmpl
	for overlay in kata dind; do
		tmpl=$([[ "$overlay" == kata ]] && echo kata-dind || echo privileged-dind)
		# The RunnerSet is here rather than in a shared base only to keep the
		# fixture one directory deep; the tracked tree keeps it in ../../base.
		# It must exist for the strategic-merge patch below to have a target,
		# which is what lets the render assertions run against this fixture.
		cat >"$root/overlays/$overlay/resources.yaml" <<-EOF
			apiVersion: actions-gateway.com/v2beta1
			kind: RunnerSet
			metadata:
			  name: ci
			  namespace: fixture
			spec:
			  gatewayRef:
			    name: fixture
			---
			apiVersion: networking.k8s.io/v1
			kind: NetworkPolicy
			metadata:
			  name: open-egress
			  namespace: fixture
			spec:
			  podSelector: {}
			  policyTypes: [Egress]
			  egress:
			    - {}
		EOF
		cat >"$root/overlays/$overlay/kustomization.yaml" <<-EOF
			apiVersion: kustomize.config.k8s.io/v1beta1
			kind: Kustomization
			resources:
			  - ../../templates/$tmpl
			  - resources.yaml
			patches:
			  # A strategic merge whose body names a DIFFERENT kind, and which
			  # mentions ClusterRunnerTemplate only as a nested value. Must not trip
			  # the JSON 6902 rule.
			  - patch: |
			      apiVersion: actions-gateway.com/v2beta1
			      kind: RunnerSet
			      metadata:
			        name: ci
			        namespace: fixture
			      spec:
			        templateRef:
			          name: $tmpl
			          kind: ClusterRunnerTemplate
			  - target:
			      group: actions-gateway.com
			      version: v2beta1
			      kind: ClusterRunnerTemplate
			      name: $tmpl
			    patch: |
			      # a comment ahead of the ops
			      - op: replace
			        path: /spec/workerImage
			        value: ghcr.io/actions-gateway/dogfood-e2e-runner:1
		EOF
	done

	cat >"$root/e2e-start.sh" <<-'EOF'
		#!/usr/bin/env bash
		main() {
			case "${E2E_VARIANT}" in
				dind|kata) ;;
				*)
					echo "error" >&2
					exit 1
					;;
			esac
		}
	EOF
}

# run_gate DIR — the gate against a fixture tree. Sets RC and GATE_OUT in the
# CALLER's shell, deliberately not via `out="$(run_gate …)"`: a command
# substitution runs in a subshell, so an RC assigned inside one never reaches
# the caller and every assertion reads a stale 0. That is how the first draft of
# this suite reported thirteen passes against thirteen broken fixtures.
RC=0
GATE_OUT=""
run_gate() {
	local root="$1"
	shift
	local log="$FIXTURE_ROOT/gate.log"
	set +e
	"$GATE" --templates-dir "$root/templates" --overlays-dir "$root/overlays" \
		--start-script "$root/e2e-start.sh" --readme "$root/README.md" "$@" >"$log" 2>&1
	RC=$?
	set -e
	GATE_OUT="$(<"$log")"
}

# expect_green NAME ROOT — the fixture as built must pass.
expect_green() {
	local name="$1" root="$2"
	shift 2
	run_gate "$root" --no-render "$@"
	die_if_killed "$name" "$RC"
	if ((RC == 0)); then
		ok "$name" "gate passes the sound fixture"
	else
		bad "$name" "gate failed a sound fixture (rc=$RC): $GATE_OUT"
	fi
}

# expect_red NAME ROOT FRAGMENT — the broken fixture must fail, naming FRAGMENT.
expect_red() {
	local name="$1" root="$2" fragment="$3"
	shift 3
	run_gate "$root" --no-render "$@"
	die_if_killed "$name" "$RC"
	if ((RC == 0)); then
		bad "$name" "gate PASSED a broken fixture; the rule is disarmed"
	elif [[ "$GATE_OUT" != *"$fragment"* ]]; then
		bad "$name" "failed, but not for the expected reason (want '$fragment'): $GATE_OUT"
	else
		ok "$name" "caught, naming '$fragment'"
	fi
}

F="$FIXTURE_ROOT/tree"

# --- the sound tree, and the false positive that shaped the parser -----------

build_fixture "$F"
expect_green "sound fixture" "$F"

# The same assertion stated as its own case: the nested templateRef.kind value in
# the RunnerSet patch is present in the sound tree above, so a regression that
# starts reading it as the patch's own kind turns that green red. Restate it
# explicitly so the reason survives a future edit to build_fixture.
if grep -q 'kind: ClusterRunnerTemplate' "$F/overlays/kata/kustomization.yaml"; then
	ok "nested templateRef.kind is present" "the sound fixture really does exercise the false positive"
else
	bad "nested templateRef.kind is present" "build_fixture no longer contains it; the green above proves nothing"
fi

# --- rule 1: entry shape -----------------------------------------------------

build_fixture "$F"
sed 's/^  name: kata-dind$/  name: kata-dind-oops/' "$F/templates/kata-dind/template.yaml" >"$F/t" &&
	mv "$F/t" "$F/templates/kata-dind/template.yaml"
expect_red "name must match directory" "$F" "templateRef names the object"

build_fixture "$F"
rm "$F/templates/plain/kustomization.yaml"
expect_red "entry needs a kustomization" "$F" "has no kustomization.yaml"

build_fixture "$F"
printf 'kind: ConfigMap\n' >>"$F/templates/plain/template.yaml"
expect_red "entry is one document" "$F" "want exactly 1"

# --- rule 2: nothing ships as the cluster default ----------------------------

build_fixture "$F"
sed 's|^metadata:$|metadata:\n  annotations:\n    actions-gateway.com/is-default-template: "true"|' \
	"$F/templates/plain/template.yaml" >"$F/t" && mv "$F/t" "$F/templates/plain/template.yaml"
expect_red "no shipped cluster default" "$F" "none may ship as the cluster default"

# --- rule 3: shipped == exercised, both directions ---------------------------

build_fixture "$F"
mkdir -p "$F/templates/gvisor"
cp "$F/templates/plain/kustomization.yaml" "$F/templates/gvisor/kustomization.yaml"
sed 's/^  name: plain$/  name: gvisor/' "$F/templates/plain/template.yaml" \
	>"$F/templates/gvisor/template.yaml"
printf 'gvisor\n' >>"$F/README.md"
expect_red "an unexercised entry cannot ship" "$F" "no reachable dogfood e2e overlay exercises them"

build_fixture "$F"
# Point the dind overlay at the inert entry: `plain` becomes exercised, so its
# exemption is stale and must be surrendered rather than kept.
sed 's|privileged-dind|plain|' "$F/overlays/dind/kustomization.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/dind/kustomization.yaml"
expect_red "a stale inert exemption is caught" "$F" "declared inert but an overlay exercises it"

build_fixture "$F"
# An overlay directory the start script will not select is not evidence.
cp -R "$F/overlays/kata" "$F/overlays/gvisor"
expect_red "an unreachable overlay is not evidence" "$F" "have no E2E_VARIANT arm"

build_fixture "$F"
rm -rf "$F/overlays/dind"
expect_red "a selectable variant needs its overlay" "$F" "with no matching directory"

build_fixture "$F"
sed '/templates\/privileged-dind/d' "$F/overlays/dind/kustomization.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/dind/kustomization.yaml"
expect_red "an overlay must consume the library" "$F" "consumes no"

# add_second_entry — have the kata overlay also run `kata-plain`, a stock-image
# entry sharing kata-dind's runtimeClassName.
add_second_entry() {
	local root="$1" entry
	mkdir -p "$root/templates/kata-plain"
	cp "$root/templates/plain/kustomization.yaml" "$root/templates/kata-plain/kustomization.yaml"
	sed 's/^  name: plain$/  name: kata-plain/' "$root/templates/plain/template.yaml" \
		>"$root/templates/kata-plain/template.yaml"
	for entry in kata-plain kata-dind; do
		sed 's/^    spec:$/    spec:\n      runtimeClassName: kata/' "$root/templates/$entry/template.yaml" >"$root/t" &&
			mv "$root/t" "$root/templates/$entry/template.yaml"
	done
	printf 'kata-plain\n' >>"$root/README.md"
	sed 's|^  - resources.yaml$|  - resources.yaml\n  - ../../templates/kata-plain\n  - kata-plain.yaml|' \
		"$root/overlays/kata/kustomization.yaml" >"$root/t" &&
		mv "$root/t" "$root/overlays/kata/kustomization.yaml"
	cat >"$root/overlays/kata/kata-plain.yaml" <<-'EOF'
		apiVersion: actions-gateway.com/v2beta1
		kind: RunnerSet
		metadata:
		  name: ci-kata-plain
		  namespace: fixture
		spec:
		  gatewayRef:
		    name: fixture
		  templateRef:
		    name: kata-plain
		    kind: ClusterRunnerTemplate
	EOF
}

# patch_second_entry ROOT OP... — append a patch on kata-plain to the overlay.
patch_second_entry() {
	local root="$1"
	shift
	{
		printf '  - target:\n      group: actions-gateway.com\n      version: v2beta1\n'
		printf '      kind: ClusterRunnerTemplate\n      name: kata-plain\n    patch: |\n'
		printf '      %s\n' "$@"
	} >>"$root/overlays/kata/kustomization.yaml"
}

build_fixture "$F"
add_second_entry "$F"
expect_green "one overlay may run two entries" "$F"

build_fixture "$F"
add_second_entry "$F"
sed 's/^    name: kata-plain$/    name: kata-dind/' "$F/overlays/kata/kata-plain.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/kata/kata-plain.yaml"
expect_red "an entry no RunnerSet names is not exercised" "$F" "no RunnerSet in it names that template"

build_fixture "$F"
add_second_entry "$F"
sed '/^  - kata-plain.yaml$/d' "$F/overlays/kata/kustomization.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/kata/kustomization.yaml"
expect_red "a RunnerSet the overlay never applies" "$F" "applies 'kata-plain', but no RunnerSet"

build_fixture "$F"
add_second_entry "$F"
sed 's/^    kind: ClusterRunnerTemplate$/    kind: RunnerTemplate/' "$F/overlays/kata/kata-plain.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/kata/kata-plain.yaml"
expect_red "a templateRef of another kind" "$F" "applies 'kata-plain', but no RunnerSet"

build_fixture "$F"
add_second_entry "$F"
patch_second_entry "$F" '- op: replace' '  path: /spec/workerImage' \
	'  value: ghcr.io/actions-gateway/dogfood-e2e-runner:1'
expect_red "a stock-image entry keeps the stock image" "$F" "on 'kata-plain', want none"

# The image op on the other entry must not stand in for this one's.
build_fixture "$F"
add_second_entry "$F"
sed 's|^      name: kata-dind$|      name: kata-plain|' "$F/overlays/kata/kustomization.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/kata/kustomization.yaml"
expect_red "an image op on the wrong entry is caught" "$F" "patches in workerImage '<none>' on 'kata-dind'"

# --- rule 4: no overlay-local template ---------------------------------------

build_fixture "$F"
cat >>"$F/overlays/kata/resources.yaml" <<-'EOF'
	---
	apiVersion: actions-gateway.com/v2beta1
	kind: ClusterRunnerTemplate
	metadata:
	  name: sneaky-copy
EOF
expect_red "no parallel copy in an overlay" "$F" "declares a ClusterRunnerTemplate"

# --- rule 5: JSON 6902 only, against a template ------------------------------

build_fixture "$F"
cat >>"$F/overlays/kata/kustomization.yaml" <<-'EOF'
	  - patch: |
	      apiVersion: actions-gateway.com/v2beta1
	      kind: ClusterRunnerTemplate
	      metadata:
	        name: kata-dind
	      spec:
	        podTemplate:
	          spec:
	            initContainers:
	              - name: dind
	                resources:
	                  requests:
	                    cpu: "3"
EOF
expect_red "a strategic merge on a template is caught" "$F" "REPLACES lists wholesale"

build_fixture "$F"
# A targeted patch whose body is a strategic merge rather than an op list.
cat >>"$F/overlays/kata/kustomization.yaml" <<-'EOF'
	  - target:
	      group: actions-gateway.com
	      version: v2beta1
	      kind: ClusterRunnerTemplate
	      name: kata-dind
	    patch: |
	      spec:
	        podTemplate:
	          spec:
	            nodeSelector:
	              disk: ssd
EOF
expect_red "a targeted non-op body is caught" "$F" "is not a JSON 6902 op list"

# --- patches items off the two-space indent ---------------------------------

# dedent_patches FILE — move every line under `patches:` left two spaces, so the
# items sit at column 0. kustomize accepts that form; the rule 5 and 8 parsers
# read only two-space items.
dedent_patches() {
	awk '
		/^patches:[[:space:]]*$/ { in_block = 1; print; next }
		in_block { sub(/^  /, "") }
		{ print }
	' "$1" >"$1.t" && mv "$1.t" "$1"
}

build_fixture "$F"
dedent_patches "$F/overlays/kata/kustomization.yaml"
expect_red "a column-0 patches list is caught" "$F" "not at two-space indent"

# Rule 5 broken at column 0: a strategic merge on a template, which the
# two-space tree reports as "REPLACES lists wholesale". Unread at column 0, it
# must still go red.
build_fixture "$F"
cat >>"$F/overlays/kata/kustomization.yaml" <<-'EOF'
	- patch: |
	    apiVersion: actions-gateway.com/v2beta1
	    kind: ClusterRunnerTemplate
	    metadata:
	      name: kata-dind
	    spec:
	      podTemplate:
	        spec:
	          initContainers:
	            - name: dind
	              resources:
	                requests:
	                  cpu: "3"
EOF
expect_red "a column-0 strategic merge is not passed unread" "$F" "not at two-space indent"

# Rule 8 broken at column 0: the template moves to v2, the overlay's target stays
# v2beta1.
build_fixture "$F"
sed 's|^apiVersion: actions-gateway.com/v2beta1$|apiVersion: actions-gateway.com/v2|' \
	"$F/templates/kata-dind/template.yaml" >"$F/t" && mv "$F/t" "$F/templates/kata-dind/template.yaml"
dedent_patches "$F/overlays/kata/kustomization.yaml"
expect_red "a column-0 unmatched target is not passed unread" "$F" "not at two-space indent"

# The key line itself: a trailing comment, or a flow list on it, hides the block
# from every parser. Both are accepted by kustomize v5.8.1 (reviewer-measured).
build_fixture "$F"
sed 's|^patches:$|patches: # cluster specifics|' "$F/overlays/kata/kustomization.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/kata/kustomization.yaml"
expect_red "a commented patches key is not passed unread" "$F" "other than a bare"

build_fixture "$F"
cat >>"$F/overlays/kata/kustomization.yaml" <<-'EOF'
	patches: [{target: {group: actions-gateway.com, version: v2beta1, kind: ClusterRunnerTemplate, name: kata-dind}, patch: "- {op: add, path: /spec/x, value: 1}"}]
EOF
expect_red "a flow-list patches key is not passed unread" "$F" "other than a bare"

# --- rule 6: the README names every entry ------------------------------------

build_fixture "$F"
printf '# fixture library\nEntries: plain, kata-dind.\n' >"$F/README.md"
expect_red "an undocumented entry is caught" "$F" "does not name library entry"

build_fixture "$F"
# The substring trap: an entry named `dind` must not count as documented on the
# strength of a sentence about `kata-dind`. The scripts/README.md gate had the
# same trap (`start.sh` matched by `e2e-start.sh`).
mkdir -p "$F/templates/dind"
cp "$F/templates/plain/kustomization.yaml" "$F/templates/dind/kustomization.yaml"
sed 's/^  name: plain$/  name: dind/' "$F/templates/plain/template.yaml" >"$F/templates/dind/template.yaml"
expect_red "a name-boundary match, not a substring" "$F" "does not name library entry 'dind'"

# --- rule 7: the render catches what rule 5 cannot ---------------------------

if command -v kubectl >/dev/null 2>&1; then
	build_fixture "$F"
	run_gate "$F"
	die_if_killed "sound fixture renders" "$RC"
	if ((RC == 0)); then
		ok "sound fixture renders" "overlays keep every load-bearing line of their base"
	else
		bad "sound fixture renders" "rc=$RC: $GATE_OUT"
	fi

	build_fixture "$F"
	# A JSON 6902 `replace` on the whole list. Rule 5 is satisfied (it IS an op
	# list) and the base's dind image and restartPolicy are gone anyway — the
	# failure mode the render half exists for.
	cat >>"$F/overlays/kata/kustomization.yaml" <<-'EOF'
		  - target:
		      group: actions-gateway.com
		      version: v2beta1
		      kind: ClusterRunnerTemplate
		      name: kata-dind
		    patch: |
		      - op: replace
		        path: /spec/podTemplate/spec/initContainers
		        value:
		          - name: dind
	EOF
	run_gate "$F"
	die_if_killed "render catches a list replacement" "$RC"
	if ((RC == 0)); then
		bad "render catches a list replacement" "gate PASSED an overlay that erased its base's init container"
	elif [[ "$GATE_OUT" != *"renders WITHOUT load-bearing lines"* ]]; then
		bad "render catches a list replacement" "failed for another reason: $GATE_OUT"
	else
		ok "render catches a list replacement" "reported the lost base lines"
	fi

	# Two entries share the line, so the one that kept it must not hide the loss.
	build_fixture "$F"
	add_second_entry "$F"
	patch_second_entry "$F" '- op: remove' '  path: /spec/podTemplate/spec/runtimeClassName'
	run_gate "$F"
	die_if_killed "a loss another entry masks is caught" "$RC"
	if ((RC == 0)); then
		bad "a loss another entry masks is caught" "gate PASSED an overlay whose kata-plain lost its runtimeClassName"
	elif [[ "$GATE_OUT" != *"runtimeClassName: kata"* ]]; then
		bad "a loss another entry masks is caught" "failed for another reason: $GATE_OUT"
	else
		ok "a loss another entry masks is caught" "reported the lost line"
	fi

	# Rule 8: the template moves to a new apiVersion, the overlay's target does
	# not. kustomize skips the patch at exit 0 and the base stays intact, so
	# rule 7 is silent.
	build_fixture "$F"
	sed 's|^apiVersion: actions-gateway.com/v2beta1$|apiVersion: actions-gateway.com/v2|' \
		"$F/templates/kata-dind/template.yaml" >"$F/t" && mv "$F/t" "$F/templates/kata-dind/template.yaml"
	run_gate "$F"
	die_if_killed "a patch that matches nothing is caught" "$RC"
	if ((RC == 0)); then
		bad "a patch that matches nothing is caught" "gate PASSED an overlay whose patch target matches no resource"
	elif [[ "$GATE_OUT" != *"matches no resource in its render"* ]]; then
		bad "a patch that matches nothing is caught" "failed for another reason: $GATE_OUT"
	else
		ok "a patch that matches nothing is caught" "reported the unmatched target"
	fi
else
	printf 'skip %-46s %s\n' "render assertions" "kubectl not on PATH"
fi

# --- rule 9: an overlay supplies its own workerImage -------------------------

# strip_worker_image KUSTOMIZATION — drop the three lines of the op that sets it.
strip_worker_image() {
	awk '
		/^[[:space:]]+- op: / { held = $0; next }
		held != "" && /^[[:space:]]+path: \/spec\/workerImage$/ { held = ""; skip = 1; next }
		held != "" { print held; held = "" }
		skip && /^[[:space:]]+value: / { skip = 0; next }
		{ print }
		END { if (held != "") print held }
	' "$1" >"$F/t" && mv "$F/t" "$1"
}

# Each overlay alone, so reading one of the two is not enough.
for overlay in kata dind; do
	build_fixture "$F"
	strip_worker_image "$F/overlays/$overlay/kustomization.yaml"
	expect_red "$overlay without its workerImage op" "$F" "overlay '$overlay' patches in workerImage '<none>'"
done

build_fixture "$F"
sed 's|dogfood-e2e-runner:1|dogfood-runner:1|' "$F/overlays/dind/kustomization.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/dind/kustomization.yaml"
expect_red "an image without the e2e tools" "$F" "patches in workerImage 'ghcr.io/actions-gateway/dogfood-runner:1'"

build_fixture "$F"
sed 's|dogfood-e2e-runner:1|dogfood-e2e-runner|' "$F/overlays/dind/kustomization.yaml" >"$F/t" &&
	mv "$F/t" "$F/overlays/dind/kustomization.yaml"
expect_red "an untagged image" "$F" "patches in workerImage 'ghcr.io/actions-gateway/dogfood-e2e-runner'"

# The library entry supplying the image itself renders correctly, so only the
# overlay's own patches show it is missing there.
build_fixture "$F"
strip_worker_image "$F/overlays/kata/kustomization.yaml"
sed 's|^spec:$|spec:\n  workerImage: ghcr.io/actions-gateway/dogfood-e2e-runner:1|' \
	"$F/templates/kata-dind/template.yaml" >"$F/t" && mv "$F/t" "$F/templates/kata-dind/template.yaml"
expect_red "an image from the library entry" "$F" "overlay 'kata' patches in workerImage '<none>'"

if command -v kubectl >/dev/null 2>&1; then
	# A later op undoes the patch: the overlay still names the image, and what
	# it applies has none.
	build_fixture "$F"
	cat >>"$F/overlays/dind/kustomization.yaml" <<-'EOF'
		  - target:
		      group: actions-gateway.com
		      version: v2beta1
		      kind: ClusterRunnerTemplate
		      name: privileged-dind
		    patch: |
		      - op: remove
		        path: /spec/workerImage
	EOF
	run_gate "$F"
	die_if_killed "a workerImage the render loses" "$RC"
	if ((RC == 0)); then
		bad "a workerImage the render loses" "gate PASSED an overlay that renders no workerImage"
	elif [[ "$GATE_OUT" != *"overlay 'dind' renders workerImage '<none>'"* ]]; then
		bad "a workerImage the render loses" "failed for another reason: $GATE_OUT"
	else
		ok "a workerImage the render loses" "reported from the render"
	fi

	# The tracked overlays, each with the op removed, so both readings are known
	# to reach the files that ship and not only the fixture's shape.
	for overlay in kata dind rootless-buildkit rootless-dind; do
		rm -rf "$F"
		mkdir -p "$F"
		cp -R deploy/templates deploy/dogfood-e2e deploy/node-profiles "$F/"
		strip_worker_image "$F/dogfood-e2e/overlays/$overlay/kustomization.yaml"
		set +e
		"$GATE" --templates-dir "$F/templates" --overlays-dir "$F/dogfood-e2e/overlays" >"$FIXTURE_ROOT/gate.log" 2>&1
		RC=$?
		set -e
		GATE_OUT="$(<"$FIXTURE_ROOT/gate.log")"
		die_if_killed "tracked $overlay overlay, op removed" "$RC"
		if ((RC == 0)); then
			bad "tracked $overlay overlay, op removed" "gate PASSED it"
		elif [[ "$GATE_OUT" != *"overlay '$overlay' patches in workerImage '<none>'"*"overlay '$overlay' renders workerImage '<none>'"* || "$GATE_OUT" != *"2 template-library check(s) failed"* ]]; then
			bad "tracked $overlay overlay, op removed" "failed for another reason: $GATE_OUT"
		else
			ok "tracked $overlay overlay, op removed" "both readings report it and nothing else does"
		fi
	done
fi

# --- the tracked tree ---------------------------------------------------------

set +e
tracked="$("$GATE" 2>&1)"
tracked_rc=$?
die_if_killed "tracked tree passes" "$tracked_rc"
set -e
if ((tracked_rc == 0)); then
	ok "tracked tree passes" "$(tail -1 <<<"$tracked")"
else
	bad "tracked tree passes" "$tracked"
fi

if ((fails > 0)); then
	printf '\n%d check-template-library assertion(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\nall check-template-library assertions passed\n'
