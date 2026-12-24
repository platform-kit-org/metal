#!/usr/bin/env bash
# The scenarios of metal on the virtual lab: a kind cluster running the
# operator, a fleet of simulated BMCs each driving a QEMU machine, and the
# bridge between them. The machines, the network and the kind cluster are the
# work of the lab tool. This script uses the lab tool only through its
# program, pk-lab, and through the inventory that pk-lab writes; what is here
# is the operator and its rounds. `mise run lab:<verb>` is how this script is
# meant to be called, because mise puts kind, kubectl, talosctl, yq and jq on
# the PATH at their pinned versions.
#
# Nothing here is part of the provisioning path. Once `up` has applied the
# manifests, the operator does the work and the only human step left is the
# approval (`approve`).
set -euo pipefail

# The tools below (realpath -m, /proc) are those of Linux. Without this,
# macOS stops at the first realpath with no word on why.
[[ $(uname -s) == Linux ]] || {
  echo "Error: the virtual lab runs on Linux only. On a Mac, run it in an ARM64 Linux VM: https://lab.platform-kit.org/reference/prerequisites/#apple-silicon" >&2
  exit 1
}

SCRIPT=${0##*/}
HELP="usage: $SCRIPT <verb>

  doctor       check the workstation for what the lab needs; every miss names its fix
  render       render the lab from its spec into <lab directory>/generated
  up           render, network, kind cluster, operator, simulated fleet, lab manifests
  status       the rack as the operator sees it, then every kind
  approve      approve every operation that waits for a person
  apply [path...]
               kubectl apply as a member of the admin group (pk-metal:admins), which
               the claim policy asks for; default: the rendered manifests
  kubeconfig   write the first Talos cluster's kubeconfig and talosconfig into the lab directory
  wait         approve and wait until every Host is Provisioned and every node Ready
  release <namespace/name>
               delete a claim, approve the shutdown it proposes, and wait until its
               Host is Available again
  day2         on a converged lab: reboot a worker and a control plane with pk-metal
               reboot, approved by a second user, and check each came back; then
               add a node label (no reboot) through an approved Config rollout, and
               check that every node has it and that no machine rebooted
  upgrade      upgrade a lab brought up on an older Talos (PK_LAB_TALOS) to the spec's
               release through an approved rollout, and check every machine runs it
  scale        on a converged lab at PK_LAB_NODES=3cp+2w: control planes 3 -> 1 -> 3,
               remove a worker, replace a control plane, back to 1; approves as wait does
  observe      check the day-2 views of a converged lab: the CLUSTER and NODE tables of
               pk-metal status, the operator's metrics, and a maintenance window that
               holds an approved operation until it opens
  pivot        move the operator from kind onto the first Talos cluster (pk-metal
               pivot), delete kind, and install the second cluster from there;
               needs a workload section (PK_LAB_WORKLOAD) and a converged lab
  backup-restore
               day 2: back the first cluster's etcd up to the operator's backup
               volume, wipe etcd on every control plane, and restore it through
               pk-metal restore and an approved etcdRecover (needs a converged lab)
  collect      write logs and object dumps to <lab directory>/diagnostics
  down         stop the fleet, delete the kind cluster, remove the network; keeps disks and caches
  reset        wipe the machines' disks and firmware state (the lab must be down)

  parts of up, for a partial rerun (they use what up rendered last):
  network | cluster | deploy | fleet | manifests

environment variables:
  PK_LAB_DIR            where the lab keeps its state: kubeconfig, logs, generated
                        deployment, secrets bundle (default: <repo>/.lab)
  PK_LAB_SPEC           the lab spec (default: <repo>/lab/lab.yaml)
  PK_LAB_NODES          the lab's size as <control planes>cp+<workers>w, e.g. 3cp+2w
                        (default: the counts in the spec); read by doctor, render and up
  PK_LAB_WORKLOAD       a second cluster for the pivot round, as <cp>cp+<w>w, e.g. 1cp+0w
                        (default: the spec's workload section, usually none)
  PK_LAB_ACCEL          how QEMU runs the machines: kvm or tcg (default: the spec's accel;
                        without one, kvm where /dev/kvm is usable, else tcg)
  PK_LAB_WAIT_TIMEOUT   seconds wait gives the lab to converge (default: 2400)
  PK_LAB_RELEASE_TIMEOUT
                        seconds release gives a machine to come back (default: 900)
  PK_LAB_DAY2_TIMEOUT   seconds day2 gives each reboot (default: 1200)
  PK_LAB_MIN_FREE_GIB   free disk doctor asks for under PK_LAB_DIR (default: 15)
  PK_LAB_TALOS          start the lab on this Talos release instead of the spec's, e.g.
                        v1.14.5, so that upgrade has something to upgrade
  PK_LAB_ROLLOUT_TIMEOUT
                        seconds a day-2 rollout may take (default: 2400)
  PK_LAB_KIND_CONFIG    the kind cluster definition (default: <repo>/lab/kind.yaml);
                        a copy with another node image is how a host still on
                        cgroup v1 runs the lab, see
                        https://lab.platform-kit.org/reference/troubleshooting/#the-kind-cluster-does-not-start"

ROOT=$(cd "$(dirname "$0")/.." && pwd)
# The two programs, as mise run build puts them into bin/. pk-lab is the lab
# tool, at the commit of platform-kit-org/lab in go.mod: this script starts
# and stops the machines, the network and the kind cluster only through it.
PK_LAB=$ROOT/bin/pk-lab
PK_METAL=$ROOT/bin/pk-metal
# The messages of pk-lab name a command to run next. The tasks of this
# scenario have the names of its commands.
export PK_LAB_HINT="mise run lab:"
LAB_DIR=$(realpath -m "${PK_LAB_DIR:-$ROOT/.lab}")
ACCEL=${PK_LAB_ACCEL:-}
# Everything rendered from the spec. Generated, never edited, never committed.
GEN=$LAB_DIR/generated
MIN_FREE_GIB=${PK_LAB_MIN_FREE_GIB:-15}
SPEC=$(realpath -m "${PK_LAB_SPEC:-$ROOT/lab/lab.yaml}")
SIZE=${PK_LAB_NODES:-}
WORKLOAD=${PK_LAB_WORKLOAD:-}
WAIT_TIMEOUT=${PK_LAB_WAIT_TIMEOUT:-2400}
RELEASE_TIMEOUT=${PK_LAB_RELEASE_TIMEOUT:-900}
DAY2_TIMEOUT=${PK_LAB_DAY2_TIMEOUT:-1200}
KIND_CONFIG=$(realpath -m "${PK_LAB_KIND_CONFIG:-$ROOT/lab/kind.yaml}")
ROLLOUT_TIMEOUT=${PK_LAB_ROLLOUT_TIMEOUT:-2400}
# The spec as committed (or as PK_LAB_SPEC names it): upgrade upgrades to
# its release, also when the lab came up on an older one through PK_LAB_TALOS.
TARGET_SPEC=$SPEC

# Fixed names, shared with files that cannot read a variable: kind.yaml names
# the kind cluster, the manifests under config name the namespace and the
# Deployment. The TalosCluster's name and the Secret its secretsRef points at
# come from the spec, through the rendered lab.env.
CLUSTER=pk-metal
NAMESPACE=pk-metal
DEPLOYMENT=pk-metal-manager
# The pivot round: the workstation's registry the first cluster pulls the
# operator image from, and the file that says the operator has moved.
REGISTRY_CONTAINER=pk-metal-lab-registry
REGISTRY_IMAGE=registry:2.8.3
PIVOT_MARK=pivoted
# The names of the files of the first Talos cluster in an earlier version of
# the lab. down and reset remove them, so that no stale file stays.
OLD_CLUSTER_FILES=(workload.kubeconfig talosconfig)
# The file that records the PK_LAB_TALOS a lab was brought up with.
TALOS_MARK=talos-override

# Every kubectl, kind and pk-metal call below talks to the lab's own kubeconfig.
# The person's ~/.kube/config is never read and never written.
export KUBECONFIG=$LAB_DIR/kubeconfig

usage() { echo "$HELP" >&2; }

die() {
  echo "Error: $*" >&2
  exit 1
}

step() { echo "== $*" >&2; }

have() { command -v "$1" >/dev/null 2>&1; }

# Runs a command of the lab tool for the lab directory. pk-lab runs in the
# repository root: a relative path in the fleet file is relative to the
# folder that pk-lab runs in.
tool() {
  [[ -x $PK_LAB ]] || die "$PK_LAB is missing. Build it: mise run build"
  (cd "$ROOT" && "$PK_LAB" "$@" --dir "$LAB_DIR")
}

# ---------------------------------------------------------------- the spec

# Renders the lab from its spec into a lab directory. The Go part of the
# scenario (internal/lab) writes the manifests, the ledger, lab.env, the
# probe file and the lab file for pk-lab. pk-lab render writes the fleet file,
# the tap list and the inventory from that lab file. pk-lab refuses when the
# lab runs other machines; then the files of the lab that runs stay as they
# are.
render_into() {
  local root=$1 spec=$2 size=$3 workload=$4 lab_dir=$5 scratch source
  [[ -r $spec ]] || die "the lab spec $spec is not readable. Point PK_LAB_SPEC at one, or unset it to use lab.yaml"
  [[ -r $KIND_CONFIG ]] || die "the kind cluster definition $KIND_CONFIG is not readable. Point PK_LAB_KIND_CONFIG at a kind config file, or unset it to use kind.yaml"
  have go || die "go is not on the PATH. Run the lab through mise (mise run lab:up), which puts it there"
  [[ -x $PK_LAB ]] || die "$PK_LAB is missing. Build it: mise run build"
  source=${spec#"$root"/}
  scratch=$(mktemp -d)
  if ! (cd "$root" && go run ./hack/labrender render --spec "$spec" --out "$scratch" --nodes "$size" --workload "$workload" --accel "$ACCEL" --source "$source" --kind-config "$KIND_CONFIG"); then
    rm -rf "$scratch"
    die "the lab spec does not render. The message above names what to fix in $spec${size:+ or in PK_LAB_NODES=$size}${workload:+ or in PK_LAB_WORKLOAD=$workload}${ACCEL:+ or in PK_LAB_ACCEL=$ACCEL}"
  fi
  if ! (cd "$root" && "$PK_LAB" render --lab "$scratch/pk-lab.yaml" --dir "$lab_dir" --source "$source"); then
    rm -rf "$scratch"
    die "the lab tool does not take the machines of $spec${size:+ at size $size}. The message above says why${size:+ (or run lab:up with the PK_LAB_NODES that the lab was brought up with)}"
  fi
  cp -R "$scratch/." "$lab_dir/generated/"
  rm -rf "$scratch"
}

render() {
  step "render $SPEC${SIZE:+ at size $SIZE} into $GEN"
  render_into "$ROOT" "$SPEC" "$SIZE" "$WORKLOAD" "$LAB_DIR"
}

# The parts of up and the later verbs work on what up rendered last, so that a
# lab brought up at one size is not resized under its feet by a command run
# without PK_LAB_NODES. Only a lab directory with nothing rendered yet is
# rendered here.
require_rendered() {
  [[ -s $GEN/lab.env && -s $GEN/inventory.yaml ]] || render
}

# Prints one value of a rendered lab.env. The values are names and numbers the
# renderer validated; the file is read, never sourced.
lab_value() {
  local gen=$1 key=$2 line
  [[ -r $gen/lab.env ]] || die "$gen/lab.env is missing. Render the lab: mise run lab:render"
  while IFS= read -r line; do
    if [[ $line == "$key="* ]]; then
      echo "${line#*=}"
      return 0
    fi
  done <"$gen/lab.env"
  die "$gen/lab.env has no $key. Render the lab again: mise run lab:render"
}

# Prints one value of a rendered lab.env, or the default when the file has no
# such key: the keys of the second cluster are there only when it is.
lab_value_or() {
  local gen=$1 key=$2 default=$3
  if grep -q "^$key=" "$gen/lab.env" 2>/dev/null; then
    lab_value "$gen" "$key"
  else
    echo "$default"
  fi
}

# reach checks every endpoint outside the workstation that the lab needs, in
# parallel, and shows them as a table: what the workstation downloads (through
# its proxy, if one is set), and what the Talos machines reach through its NAT
# (their DNS and NTP servers from the spec's patches, the registries, the
# discovery service). A guest or captive network often lets the workstation's
# own resolver and web traffic out and blocks the rest. It fails when an
# endpoint the lab needs does not answer; an optional one only warns.
reach() {
  local probes=$1 misses
  echo "      outside endpoints the lab needs (the machines go through this workstation's NAT, without its proxy):" >&2
  misses=$("$PK_LAB" reach --count --probes "$probes") || misses=
  if [[ -z $misses ]]; then
    echo "MISS  the outside endpoints could not be checked; the message above says why" >&2
    return 1
  fi
  (( misses == 0 ))
}

# ---------------------------------------------------------------- doctor

# Prints a line for a check and fails when the check fails. A check is a
# description, a fix and a command; the command's exit status is the verdict.
check() {
  local what=$1 fix=$2
  shift 2
  if "$@" >/dev/null 2>&1; then
    echo "ok    $what" >&2
    return 0
  fi
  echo "MISS  $what" >&2
  echo "      fix: $fix" >&2
  return 1
}

# A line of information in doctor's output: neither a pass nor a miss.
note() { echo "note  $*" >&2; }

# The number of checks that failed.
DOCTOR_MISSES=0

doctor_miss() { DOCTOR_MISSES=$((DOCTOR_MISSES + 1)); }

# The proxy settings the lab's processes inherit, if any.
proxy_in_use() { [[ -n ${HTTPS_PROXY:-}${https_proxy:-}${HTTP_PROXY:-}${http_proxy:-} ]]; }

cgroup_v2() { [[ -f /sys/fs/cgroup/cgroup.controllers ]]; }

# Builds pk-lab from the commit of lab in go.mod, as mise run build:pk-lab
# does. doctor runs before a build, and a build that fails is a miss with a
# fix, not the end of doctor.
build_pk_lab() {
  local root=$1
  have go || die "go is not on the PATH. Run the lab through mise (mise run lab:doctor), which puts it there"
  (cd "$root" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o bin/ github.com/platform-kit-org/lab/cmd/pk-lab)
}

# The checks of the workstation: first the checks of the lab tool (pk-lab
# doctor: the machines, the network, the kind cluster, memory and disk), then
# what only the operator and Talos need.
doctor() {
  local root=$1 lab_dir=$2 spec=$3 size=$4 workload=$5 min_free_gib=$6 kind_config=$7
  local preview problem built=0 rendered=0 name tool_args tool_misses
  DOCTOR_MISSES=0

  # pk-lab is built first: its doctor command does the checks of the lab
  # tool. Then the spec is rendered into a scratch lab directory: the lab file
  # for pk-lab says which machines the lab runs (architecture, accelerator,
  # memory), and so what to check. doctor changes nothing in the lab
  # directory, and a lab that is up keeps the files it was rendered from. The
  # subshells keep a die from ending doctor.
  note "compiling pk-lab and the render command; the first run downloads the Go modules"
  preview=$(mktemp -d)
  if problem=$( (build_pk_lab "$root") 2>&1 ); then
    built=1
    if problem=$( (render_into "$root" "$spec" "$size" "$workload" "$preview") 2>&1 ); then
      rendered=1
    fi
  fi

  if (( built )); then
    tool_args=(--min-free-gib "$min_free_gib")
    if (( rendered )); then
      tool_args+=(--lab "$preview/generated/pk-lab.yaml" --source "${spec#"$root"/}")
    else
      # Without the machines of the spec, pk-lab checks for machines of the
      # workstation's own architecture, and for the kind cluster.
      tool_args+=(--kind-config "$kind_config")
    fi
    tool_misses=$(tool doctor --count "${tool_args[@]}") || tool_misses=1
    DOCTOR_MISSES=$((DOCTOR_MISSES + tool_misses))
  fi

  for name in go kubectl talosctl jq; do
    check "$name" "mise install (the version is pinned in mise.toml)" have "$name" || doctor_miss
  done
  if docker info >/dev/null 2>&1; then
    # The image build (hack/image.sh) uses RUN --mount, which needs
    # BuildKit. Without buildx, lab:up fails late, after the network and kind.
    check "docker buildx (the image build uses BuildKit)" \
      "install the buildx plugin of Docker (Debian and Ubuntu: docker-buildx; Fedora and RHEL: docker-buildx-plugin), or install Docker Engine from https://docs.docker.com/engine/install/" \
      docker buildx version || doctor_miss
  fi
  if [[ $kind_config == "$ROOT/lab/kind.yaml" ]]; then
    # The kubelet of Kubernetes 1.35 and later refuses to start on cgroup v1,
    # and kind then fails after a minute with a kubeadm stack trace that does
    # not mention cgroups at all. Somebody who brings their own kind config
    # has chosen their node image and is not second-guessed.
    check "cgroup v2 (the Kubernetes 1.36 in the kind node needs it)" \
      "boot with systemd.unified_cgroup_hierarchy=1, or run an older Kubernetes: copy kind.yaml, set image: kindest/node:v1.34.0, and point PK_LAB_KIND_CONFIG at the copy" \
      cgroup_v2 || doctor_miss
  fi
  if proxy_in_use; then
    note "a proxy is set. The operator in kind gets it from lab:up; the Talos machines do not: see https://metal.platform-kit.org/reference/lab/lab-yaml/#change-the-talos-patches"
  fi

  # The render's own messages are the fix, so they are shown instead of a
  # generic one.
  if (( rendered )); then
    reach "$preview/generated/probes.yaml" || doctor_miss
    echo "ok    the lab spec renders${size:+ at size $size}: $(lab_value "$preview/generated" ARCH) machines under $(lab_value "$preview/generated" ACCEL)" >&2
  else
    if (( built )); then
      echo "MISS  the lab spec renders${size:+ at size $size}" >&2
    else
      echo "MISS  pk-lab builds (the checks of the lab tool did not run)" >&2
    fi
    sed 's/^/      /' <<<"$problem" >&2
    # A blocked module proxy is not a fault of the spec.
    if grep -qE 'proxy\.golang\.org|dial tcp|i/o timeout' <<<"$problem"; then
      echo "      fix: the Go module proxy does not answer. Set HTTPS_PROXY, or set GOPROXY to a mirror" >&2
    fi
    doctor_miss
  fi
  rm -rf "$preview"

  (( DOCTOR_MISSES == 0 )) || die "$DOCTOR_MISSES prerequisite(s) missing, see the fix under each MISS above."
  echo "the workstation has what the lab needs" >&2
}

# ---------------------------------------------------------------- up, in parts

# The kind cluster of the lab tool, and the kubeconfig of the second person of
# the day-2 rounds and the tutorials.
operator_cluster_up() {
  local lab_dir=$1
  tool up cluster
  impersonating_kubeconfig "$lab_dir/kubeconfig" "$lab_dir/admin.kubeconfig" lab-admin
}

# A YAML string, quoted: the proxy settings are the person's text.
yaml_string() { jq -n --arg v "$1" '$v'; }

# Writes a patch that gives the manager the workstation's proxy, and prints its
# file name; prints nothing, and removes an old patch, when no proxy is set. The
# manager registers image builds with the Talos image factory and downloads the
# installer images from it, which behind a proxy only the proxy reaches. The lab network, kind's service and pod networks
# (kind's defaults, kind.yaml changes neither) and the cluster's own names
# must not go through it.
write_proxy_patch() {
  local dir=$1
  local https=${HTTPS_PROXY:-${https_proxy:-}} http=${HTTP_PROXY:-${http_proxy:-}}
  local skip="10.77.0.0/24,10.96.0.0/16,10.244.0.0/16,.svc,.cluster.local,localhost,127.0.0.1"
  local site_skip=${NO_PROXY:-${no_proxy:-}}
  if [[ -z $https$http ]]; then
    rm -f "$dir/proxy.yaml"
    return 0
  fi
  [[ -n $site_skip ]] && skip="$skip,$site_skip"
  {
    echo "# Generated by $SCRIPT from the proxy settings of the shell that ran it."
    echo "apiVersion: apps/v1"
    echo "kind: Deployment"
    echo "metadata:"
    echo "  name: $DEPLOYMENT"
    echo "  namespace: $NAMESPACE"
    echo "spec:"
    echo "  template:"
    echo "    spec:"
    echo "      containers:"
    echo "        - name: manager"
    echo "          env:"
    if [[ -n $https ]]; then
      printf '            - name: HTTPS_PROXY\n              value: %s\n' "$(yaml_string "$https")"
    fi
    if [[ -n $http ]]; then
      printf '            - name: HTTP_PROXY\n              value: %s\n' "$(yaml_string "$http")"
    fi
    printf '            - name: NO_PROXY\n              value: %s\n' "$(yaml_string "$skip")"
  } > "$dir/proxy.yaml"
  echo proxy.yaml
}

# Generates <lab_dir>/deploy: a kustomization on top of config/lab that
# adds what is only known now. One `kubectl apply -k` then carries everything,
# and because the ledger ConfigMap's name follows its content, a changed fleet
# rolls the manager without anybody restarting it.
write_deploy_dir() {
  local root=$1 lab_dir=$2 gen=$3 image=$4
  local dir=$lab_dir/deploy base stamp proxy_patch bundle_secret workload_secret
  bundle_secret=$(lab_value "$gen" BUNDLE_SECRET)
  workload_secret=$(lab_value_or "$gen" WORKLOAD_BUNDLE_SECRET "")
  mkdir -p "$dir"
  chmod 700 "$dir"

  # The cluster secrets bundle: generated here, on the person's workstation, by
  # the person's own talosctl, and handed to the operator as the Secret the
  # TalosCluster's secretsRef names. The operator has no code path that makes
  # one. It is generated once and kept, so that machines installed before a
  # `down` still belong to the cluster after the next `up`.
  if [[ ! -s $dir/secrets.yaml ]]; then
    echo "  generating a Talos secrets bundle (kept in $dir)" >&2
    (umask 077 && talosctl gen secrets --output-file "$dir/secrets.yaml" >&2) \
      || die "talosctl could not generate a secrets bundle. Check the tool: talosctl version --client"
  fi

  # The second cluster of the pivot round gets its own bundle, made the same
  # way. Its Secret starts on kind and moves with the operator.
  if [[ -n $workload_secret && ! -s $dir/workload-secrets.yaml ]]; then
    echo "  generating a Talos secrets bundle for the second cluster (kept in $dir)" >&2
    (umask 077 && talosctl gen secrets --output-file "$dir/workload-secrets.yaml" >&2) \
      || die "talosctl could not generate a secrets bundle. Check the tool: talosctl version --client"
  fi

  # The ledger the operator joins Assets against: BMC MAC -> the URL its
  # simulator listens on. Rendered with the fleet, so the two cannot disagree.
  cp "$gen/ledger.yaml" "$dir/ledger.yaml"

  base=$(realpath --relative-to="$dir" "$root/config/lab")
  stamp=$(realpath --relative-to="$dir" "$root/config/name-stamp")
  proxy_patch=$(write_proxy_patch "$dir")
  # The operator builds the boot media for the machines' architecture.
  cat > "$dir/arch.yaml" <<EOF
- op: add
  path: /spec/template/spec/containers/0/args/-
  value: --machine-arch=$(lab_value "$gen" ARCH)
EOF
  cat > "$dir/kustomization.yaml" <<EOF
# Generated by $SCRIPT. Do not edit; rerun: mise run lab:load
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - $base
images:
  - name: pk-metal
    newName: ${image%:*}
    newTag: "${image##*:}"
configMapGenerator:
  - name: pk-metal-ledger
    namespace: $NAMESPACE
    behavior: replace
    files:
      - ledger.yaml
secretGenerator:
  - name: $bundle_secret
    namespace: $NAMESPACE
    files:
      - secrets.yaml
    options:
      # The TalosCluster names this Secret in its secretsRef, which is not a
      # reference kustomize knows how to rewrite.
      disableNameSuffixHash: true
EOF
  if [[ -n $workload_secret ]]; then
    cat >> "$dir/kustomization.yaml" <<EOF
  - name: $workload_secret
    namespace: $NAMESPACE
    files:
      - secrets.yaml=workload-secrets.yaml
    options:
      disableNameSuffixHash: true
EOF
  fi
  cat >> "$dir/kustomization.yaml" <<EOF
patches:
  - path: arch.yaml
    target:
      group: apps
      version: v1
      kind: Deployment
      name: $DEPLOYMENT
EOF
  if [[ -n $proxy_patch ]]; then
    printf '  - path: %s\n' "$proxy_patch" >> "$dir/kustomization.yaml"
    echo "  the manager gets this shell's proxy settings ($dir/$proxy_patch)" >&2
  fi
  # The API server writes the username of the person who asks into
  # requested-by and the guard lifts (config/name-stamp). It needs
  # MutatingAdmissionPolicy v1, Kubernetes 1.36: a kind node of an older
  # release goes without, and a person then types their username.
  if [[ $(kubectl get --raw /apis/admissionregistration.k8s.io/v1) == *'"mutatingadmissionpolicies"'* ]]; then
    printf 'components:\n  - %s\n' "$stamp" >> "$dir/kustomization.yaml"
  else
    note "this Kubernetes has no MutatingAdmissionPolicy v1 (1.36 or later): in the tutorials, set metal.platform-kit.org/requested-by to your username, and write '<username>: ' in front of the reason of a guard lift"
  fi
}

deploy() {
  local root=$1 lab_dir=$2 gen=$3 cluster=$4
  local image
  step "operator image"
  image=$("$root/hack/image.sh" build)
  kind load docker-image "$image" --name "$cluster" >&2 \
    || die "kind could not load $image into the cluster. Is the cluster up? mise run lab:up"

  step "operator deployment ($image)"
  write_deploy_dir "$root" "$lab_dir" "$gen" "$image"
  # Server-side apply: the CRDs are larger than the annotation client-side
  # apply would have to store them in.
  kubectl apply --server-side --force-conflicts -k "$lab_dir/deploy" >&2
  kubectl wait --for=condition=Established crd --all --timeout=60s >&2
  kubectl -n "$NAMESPACE" rollout status "deployment/$DEPLOYMENT" --timeout=180s >&2 \
    || die "the manager did not become ready. Its log says why:
  kubectl --kubeconfig $lab_dir/kubeconfig -n $NAMESPACE logs deployment/$DEPLOYMENT"
}

# A member of the platform admins, for kubectl. The claim policy lets only that
# group give a claim an OS (spec.os) or waive its approval, and kind's own admin
# is not in it, so the lab impersonates a member: the group config/lab
# binds. A binding does not make anybody a member: a real site puts its people
# into the group through client certificates (O=) or its identity provider.
ADMIN_AS=(--as=lab-admin --as-group=pk-metal:admins --as-group=system:authenticated)

# Writes a kubeconfig that acts as another person: the lab's admin
# impersonates the user. Proposing and approving must be two people (the lab
# forbids an approval by whoever proposed or requested a change:
# selfApproval: Forbidden, config/lab/approval.yaml), and the lab has one
# admin. system:masters gives the user the permissions; pk-metal:admins is the
# group the claim policy asks for.
impersonating_kubeconfig() {
  local from=$1 to=$2 user=$3
  (umask 077 && IMPERSONATE=$user yq '
    .users[].user.as = strenv(IMPERSONATE)
    | .users[].user["as-groups"] = ["system:masters", "pk-metal:admins", "system:authenticated"]' "$from" >"$to.tmp") \
    || die "could not write $to from $from. Check that yq is on the PATH: mise run lab:doctor"
  mv "$to.tmp" "$to"
}

# Applies manifests as a member of the platform admins.
admin_apply() {
  local path args=()
  for path in "$@"; do
    [[ -e $path ]] || die "$path does not exist. Name manifest files or directories, e.g.: mise run lab:apply .lab/generated/manifests/30-claims.yaml"
    args+=(-f "$path")
  done
  kubectl apply --server-side "${ADMIN_AS[@]}" "${args[@]}" >&2
}

manifests_apply() {
  local gen=$1
  step "lab manifests"
  admin_apply "$gen/manifests/"
}

# A lab brought up with PK_LAB_TALOS runs an older release than the spec. An
# up without it renders the spec's release and so starts the upgrade outside
# lab:upgrade, and its checks. The override is recorded, and an up without it
# is refused while the cluster still asks for the recorded release. Once the
# cluster asks for another one (lab:upgrade ran), the record is dropped; reset
# drops it with the disks.
talos_override_guard() {
  local lab_dir=$1 gen=$2 override=$3
  local record=$lab_dir/$TALOS_MARK recorded cluster_name current
  if [[ -n $override ]]; then
    mkdir -p "$lab_dir"
    echo "$override" >"$record"
    return 0
  fi
  [[ -s $record ]] || return 0
  recorded=$(<"$record")
  cluster_name=$(lab_value_or "$gen" TALOS_CLUSTER "")
  current=""
  [[ -z $cluster_name || ! -s $lab_dir/kubeconfig ]] \
    || current=$(kubectl get taloscluster "$cluster_name" --output jsonpath='{.spec.talosVersion}' 2>/dev/null) || current=""
  if [[ -n $current && $current != "$recorded" ]]; then
    rm -f "$record"
    return 0
  fi
  die "this lab was brought up on Talos $recorded (PK_LAB_TALOS). Without it, up applies the
  spec's release and starts an upgrade outside lab:upgrade. Do one of these:
    PK_LAB_TALOS=$recorded mise run lab:up                (keep the release)
    mise run lab:upgrade                                  (upgrade through a rollout)
    mise run lab:down && mise run lab:reset && mise run lab:up   (start again)"
}

up() {
  local root=$1 lab_dir=$2 spec=$3 size=$4 workload=$5 gen=$6 cluster=$7 min_free_gib=$8 kind_config=$9
  local talos_override=${10}
  pivoted_guard "$lab_dir"
  doctor "$root" "$lab_dir" "$spec" "$size" "$workload" "$min_free_gib" "$kind_config"
  talos_override_guard "$lab_dir" "$gen" "$talos_override"
  # A running lab is not resized or given other machines: pk-lab render
  # refuses, and nothing under the lab directory changes.
  render
  tool up network
  operator_cluster_up "$lab_dir"
  deploy "$root" "$lab_dir" "$gen" "$cluster"
  tool up fleet
  manifests_apply "$gen"
  cat >&2 <<EOF

The lab is up. The operator now enrolls the machines and proposes to boot them.
  watch and approve: mise run lab:top   (a shows a plan, y approves it)
  afterwards:        mise run lab:kubeconfig
EOF
}

# ---------------------------------------------------------------- day to day

require_cluster() {
  local lab_dir=$1
  [[ -s $lab_dir/kubeconfig ]] || die "the lab is not up ($lab_dir/kubeconfig is missing). Bring it up: mise run lab:up"
}

status() {
  local lab_dir=$1
  require_cluster "$lab_dir"
  # Exits non-zero when something is blocked or failed; the listing that
  # follows is still wanted then.
  "$PK_METAL" status || true
  echo
  # The category metal names every kind of the operator.
  kubectl get metal --all-namespaces
}

# Prints "<namespace> <name>" for every operation that waits for approval, as
# pk-metal status says. Status exits 2 when one waits: that is no error here.
# With a host, only the operations of that Host.
pending_operations() {
  local host=${1:-}
  { "$PK_METAL" status -o json || (( $? == 2 )); } | jq -r --arg host "$host" '
    .operations[]
    | select(.awaitsApproval)
    | select($host == "" or .host == $host)
    | "\(.namespace) \(.name)"'
}

# Approves every pending operation (of the host, if one is given) as the
# kubeconfig's user and prints how many that were. An approval that fails is
# reported by pk-metal and not counted.
approve_pending() {
  local host=${1:-}
  local namespace name pending count=0
  # A cluster that does not answer has nothing to approve; the callers poll.
  pending=$(pending_operations "$host") || pending=""
  [[ -n $pending ]] || { echo 0; return 0; }
  while read -r namespace name; do
    [[ -n $name ]] || continue
    # --yes: this is the unattended path; approve would otherwise ask.
    if "$PK_METAL" approve --yes -n "$namespace" "$name" >&2; then
      count=$((count + 1))
    fi
  done <<<"$pending"
  echo "$count"
}

approve() {
  local lab_dir=$1
  local count
  require_cluster "$lab_dir"
  count=$(approve_pending)
  if (( count == 0 )); then
    echo "no operation waits for approval yet. Run it again when mise run lab:status shows AwaitingApproval (or approve in mise run lab:top)." >&2
  else
    echo "approved $count operation(s)" >&2
  fi
}

# Prints the decoded value of a Secret: the named key, or the only key when the
# Secret has exactly one.
secret_value() {
  local namespace=$1 name=$2 key=$3
  kubectl -n "$namespace" get secret "$name" --output json | jq -r --arg key "$key" '
    .data
    | if has($key) then .[$key]
      elif length == 1 then .[]
      else error("secret has no key \($key) and more than one other")
      end' | base64 --decode
}

# Writes a Secret's value to a file only the owner can read. The file appears
# complete or not at all: callers poll, and half a kubeconfig is worse than none.
# Every step is checked by hand because callers run this under `||`, where the
# shell's errexit does not apply.
secret_to_file() {
  local namespace=$1 name=$2 key=$3 file=$4
  if (umask 077 && secret_value "$namespace" "$name" "$key" >"$file.tmp") 2>/dev/null && [[ -s $file.tmp ]]; then
    mv "$file.tmp" "$file"
  else
    rm -f "$file.tmp"
    return 1
  fi
}

# Writes a cluster's kubeconfig and talosconfig to the files named. Returns
# non-zero, quietly, while the operator has not published them yet: wait()
# polls this.
kubeconfig_fetch() {
  local cluster_name=$1 kube_file=$2 talos_file=$3
  local refs kube_ns kube_name talos_ns talos_name
  refs=$(kubectl get taloscluster "$cluster_name" --output json 2>/dev/null | jq -r '
    [.status.kubeconfigSecretRef.namespace // "", .status.kubeconfigSecretRef.name // "",
     .status.talosconfigSecretRef.namespace // "", .status.talosconfigSecretRef.name // ""]
    | @tsv') || return 1
  IFS=$'\t' read -r kube_ns kube_name talos_ns talos_name <<<"$refs"
  [[ -n $kube_name ]] || return 1
  secret_to_file "${kube_ns:-$NAMESPACE}" "$kube_name" kubeconfig "$kube_file" || return 1
  if [[ -n $talos_name ]]; then
    secret_to_file "${talos_ns:-$NAMESPACE}" "$talos_name" talosconfig "$talos_file" || return 1
  fi
}

kubeconfig() {
  local lab_dir=$1 cluster_name=$2
  require_cluster "$lab_dir"
  kubeconfig_fetch "$cluster_name" "$lab_dir/first.kubeconfig" "$lab_dir/first.talosconfig" \
    || die "TalosCluster $cluster_name has not published a kubeconfig yet. It does once the first
  control plane is bootstrapped; see where things stand: mise run lab:status"
  cat >&2 <<EOF
wrote $lab_dir/first.kubeconfig and $lab_dir/first.talosconfig
  export KUBECONFIG=$lab_dir/first.kubeconfig
  export TALOSCONFIG=$lab_dir/first.talosconfig
EOF
}

# One line that says where the lab stands, with the Ready nodes of the cluster
# behind kube_file; the waits print it when it changes.
progress() {
  local kube_file=$1
  local hosts operations held nodes="-"
  hosts=$(kubectl get hosts --output json | jq -r '
    [.items[] | .status.phase // "Unknown"] | group_by(.) | map("\(length) \(.[0])") | join(", ")')
  # A failed operation is the usual reason a host stops moving, and nothing
  # else on this line would show it.
  operations=$(kubectl get hostoperations --all-namespaces --output json | jq -r '
    [.items[] | .status.phase // "Unknown"] | group_by(.) | map("\(length) \(.[0])") | join(", ")')
  # A claim the operator holds proposes nothing, so the hosts and operations
  # above stand still without saying why. The hold reason says it.
  held=$(kubectl get hostclaims --all-namespaces --output json | jq -r '
    [.items[] | .status.blockedOn // empty] | group_by(.) | map("\(length) \(.[0])") | join(", ")')
  if [[ -s $kube_file ]]; then
    nodes=$(kubectl --kubeconfig "$kube_file" --request-timeout=5s get nodes --output json 2>/dev/null | jq -r '
      [.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length') || nodes="-"
  fi
  echo "hosts: ${hosts:-none}; operations: ${operations:-none}; claims held: ${held:-none}; workload nodes Ready: $nodes"
}

# Succeeds when the operator reports hosts Provisioned machines and the
# cluster behind kube_file has nodes Ready nodes.
cluster_converged() {
  local hosts=$1 kube_file=$2 nodes=$3
  local provisioned ready
  provisioned=$(kubectl get hosts --output json | jq '[.items[] | select(.status.phase == "Provisioned")] | length')
  (( provisioned == hosts )) || return 1
  [[ -s $kube_file ]] || return 1
  ready=$(kubectl --kubeconfig "$kube_file" --request-timeout=5s get nodes --output json 2>/dev/null | jq '
    [.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length') || return 1
  (( ready == nodes ))
}

# Prints what failed when a claim is held because its operation failed, or a
# boot asset cannot be built; nothing otherwise. Such a claim waits for a person (pk-metal retry), so an unattended
# wait would only run into its deadline.
failed_operations() {
  local held
  # A boot asset whose build failed, or that has no builder, holds its machine
  # before any operation is proposed; it waits for a person just the same.
  kubectl get bootassets --output json | jq -r '
    .items[] | . as $ba | (.status.conditions // [])[]
    | select(.type == "Ready" and (.reason == "BuildFailed" or .reason == "BuilderUnavailable"))
    | "bootasset \($ba.metadata.name): \(.reason): \(.message)"'
  held=$(kubectl get hostclaims --all-namespaces --output json | jq -r '
    [.items[] | select(.status.blockedOn == "OperationFailed")] | length')
  (( held > 0 )) || return 0
  kubectl get hostoperations --all-namespaces --output json | jq -r '
    .items[] | select(.status.phase == "Failed")
    | "\(.metadata.namespace)/\(.metadata.name): " + (
        [(.status.steps // [])[] | select((.message // "") != "") | "\(.name // .action // "step"): \(.message)"]
        + [(.status.conditions // [])[] | select(.status == "False" or .type == "Failed") | "\(.type) \(.reason): \(.message)"]
        | join("; "))'
}

# The unattended run: stands in for the person by approving whatever is
# proposed, and holds until the operator reports hosts Provisioned machines and
# the TalosCluster has nodes Ready nodes. wait runs it for the first cluster,
# pivot for the second; each fetches the cluster's files to the names given.
wait_converged() {
  local cluster_name=$1 kube_file=$2 talos_file=$3 hosts=$4 nodes=$5 timeout=$6
  local line failed last="" deadline=$((SECONDS + timeout))
  step "waiting up to ${timeout}s for $hosts Provisioned hosts and $nodes Ready nodes in $cluster_name (from $(date '+%F %T %Z'))"
  while true; do
    approve_pending >/dev/null || true
    kubeconfig_fetch "$cluster_name" "$kube_file" "$talos_file" || true
    if cluster_converged "$hosts" "$kube_file" "$nodes"; then
      echo "converged after $((SECONDS - (deadline - timeout)))s: $(progress "$kube_file")" >&2
      return 0
    fi
    line=$(progress "$kube_file" 2>/dev/null || echo "the lab cluster does not answer")
    if [[ $line != "$last" ]]; then
      echo "  [$(date '+%F %T %Z')] $line" >&2
      last=$line
    fi
    failed=$(failed_operations 2>/dev/null || true)
    [[ -z $failed ]] || die "something failed and waits for a person:
$failed
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect;
  retry it: bin/pk-metal --kubeconfig $KUBECONFIG retry <namespace>/<operation> (named above)"
    (( SECONDS < deadline )) || die "TalosCluster $cluster_name did not converge within ${timeout}s. Last state: $line
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect;
  or wait longer: run the task again with PK_LAB_WAIT_TIMEOUT=3600"
    sleep 15
  done
}

# Prints the name of the Host that the claim namespace/name holds, or nothing.
claim_host() {
  local namespace=$1 name=$2
  kubectl get hosts --output json | jq -r --arg ns "$namespace" --arg name "$name" '
    .items[] | select(.spec.claimRef.namespace == $ns and .spec.claimRef.name == $name) | .metadata.name'
}

host_phase() { kubectl get host "$1" --output jsonpath='{.status.phase}' 2>/dev/null; }

claim_gone() { ! kubectl -n "$1" get hostclaim "$2" >/dev/null 2>&1; }

# Deletes a claim and waits until its machine is back: the claim is gone and its
# Host is Available again. A machine that runs its node is shut down only after
# a person approves (unless the claim waived approval); like wait, this stands
# in for that person through pk-metal approve. The outcome is what is checked,
# not the operation: a released machine that still shows its claim, or a Host
# that is not Available, is a failure however the operations ended.
release() {
  local lab_dir=$1 claim=$2 timeout=$3
  local namespace name host phase deadline=$((SECONDS + timeout))
  require_cluster "$lab_dir"
  [[ $claim == */* ]] || die "name the claim as namespace/name, e.g.: mise run lab:release default/node-3"
  namespace=${claim%%/*}
  name=${claim#*/}
  kubectl -n "$namespace" get hostclaim "$name" >/dev/null \
    || die "there is no HostClaim $claim. See the claims: kubectl --kubeconfig $lab_dir/kubeconfig get hostclaims -A"
  host=$(claim_host "$namespace" "$name")
  [[ -n $host ]] || die "HostClaim $claim holds no Host yet, so there is nothing to release. See where it stands: mise run lab:status"

  step "releasing $claim (Host $host), waiting up to ${timeout}s for the Host to be Available"
  # The release is lab-admin's request (the requested-by policy wants its
  # name on the claim first), so that the kind admin may approve its result.
  kubectl -n "$namespace" annotate hostclaim "$name" --overwrite "${ADMIN_AS[@]}" \
    metal.platform-kit.org/requested-by=lab-admin >&2
  kubectl -n "$namespace" delete hostclaim "$name" --wait=false "${ADMIN_AS[@]}" >&2
  while true; do
    approve_pending >/dev/null || true
    phase=$(host_phase "$host") || phase=""
    if claim_gone "$namespace" "$name" && [[ $phase == Available ]]; then
      echo "released after $((SECONDS - (deadline - timeout)))s: Host $host is Available, $claim is gone" >&2
      return 0
    fi
    (( SECONDS < deadline )) || die "the release of $claim did not finish within ${timeout}s: Host $host is ${phase:-unknown}.
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect;
  or wait longer: PK_LAB_RELEASE_TIMEOUT=1800 mise run lab:release $claim"
    sleep 10
  done
}

# ---------------------------------------------------------------- day 2

# Prints the value of a guard-lift annotation that the lab's admin sets for the
# reason $1: "<username>: <reason>". The guard-lift policy accepts no other form
# (config/policy/guard-lift.yaml), and the username must be the one the
# cluster reports for the caller, so it is asked, not assumed.
guard_lift() {
  local why=$1 user
  user=$(kubectl auth whoami --output jsonpath='{.status.userInfo.username}') \
    || die "kubectl auth whoami did not answer, so the lab cannot name who lifts the guard. Check the cluster: kubectl --kubeconfig $KUBECONFIG cluster-info"
  [[ -n $user ]] || die "the cluster reports no username for $KUBECONFIG, so the lab cannot name who lifts the guard. Check it: kubectl --kubeconfig $KUBECONFIG auth whoami"
  printf '%s: %s' "$user" "$why"
}

# Prints the name of a TalosNode of the role whose Host is Provisioned, or
# nothing. A released machine runs no node, so it is skipped.
running_node() {
  local role=$1
  local placed
  placed=$(kubectl get hosts --output json | jq -c '
    [.items[] | select(.status.phase == "Provisioned") | .spec.os.nodeRef.name // empty]')
  kubectl get talosnodes --output json | jq -r --arg role "$role" --argjson placed "$placed" '
    [.items[] | select(.spec.role == $role) | .metadata.name | select(. as $n | $placed | index($n))]
    | sort | first // empty'
}

control_plane_count() {
  local cluster_name=$1
  kubectl get talosnodes --output json | jq --arg cluster "$cluster_name" '
    [.items[] | select(.spec.clusterRef.name == $cluster and .spec.role == "controlplane")] | length'
}

# Prints the kubelet's boot ID of a workload node. It changes on every boot,
# whoever rebooted the machine, which makes it the outcome a reboot is checked
# against instead of the operation's own word.
boot_id() {
  local kube_file=$1 node=$2
  kubectl --kubeconfig "$kube_file" --request-timeout=5s get node "$node" \
    --output jsonpath='{.status.nodeInfo.bootID}' 2>/dev/null
}

# Succeeds when the workload node is Ready and schedulable.
node_back() {
  local kube_file=$1 node=$2
  kubectl --kubeconfig "$kube_file" --request-timeout=5s get node "$node" --output json 2>/dev/null | jq -e '
    (.spec.unschedulable // false | not)
    and any(.status.conditions[]?; .type == "Ready" and .status == "True")' >/dev/null
}

# Reboots one node the way a person does: pk-metal reboot proposes it, a
# second person approves it, and the operator cordons, drains, reboots and
# uncordons. The outcome is checked on the workload cluster, not only on the
# operation: the node's boot ID changed, and it is Ready and schedulable.
day2_reboot_node() {
  local lab_dir=$1 proposer=$2 node=$3 override=$4 timeout=$5
  local kube_file=$lab_dir/first.kubeconfig
  local before after ref namespace name phase message deadline=$((SECONDS + timeout))
  before=$(boot_id "$kube_file" "$node") \
    || die "the workload cluster does not answer for node $node. Fetch its kubeconfig: mise run lab:kubeconfig"
  [[ -n $before ]] || die "node $node reports no boot ID. See the nodes: kubectl --kubeconfig $kube_file get nodes"

  step "rebooting $node through pk-metal reboot, waiting up to ${timeout}s"
  ref=$("$PK_METAL" --kubeconfig "$proposer" reboot "$node" | tee /dev/stderr \
    | sed -n 's/^proposed \([^:]*\):.*/\1/p')
  [[ $ref == */* ]] || die "pk-metal reboot $node proposed no operation it named. Run it by hand to see why:
  KUBECONFIG=$proposer bin/pk-metal reboot $node"
  namespace=${ref%%/*}
  name=${ref#*/}
  if [[ -n $override ]]; then
    # A cluster with one control plane has no etcd majority without it, so
    # the cluster guard would hold its reboot forever. This is the case the
    # override is documented for (docs site: concepts/cluster-guard).
    kubectl -n "$namespace" annotate hostoperation "$name" "metal.platform-kit.org/override-cluster-guard=$override" >&2
  fi

  while true; do
    approve_pending >/dev/null || true
    phase=$(kubectl -n "$namespace" get hostoperation "$name" --output jsonpath='{.status.phase}' 2>/dev/null) || phase=""
    case "$phase" in
      Succeeded)
        after=$(boot_id "$kube_file" "$node") || after=""
        [[ -n $after && $after != "$before" ]] || die "operation $ref succeeded, but node $node did not boot again
  (boot ID $before before, ${after:-unknown} after). Collect the evidence: mise run lab:collect"
        node_back "$kube_file" "$node" || die "operation $ref succeeded, but node $node is not Ready and schedulable.
  See it: kubectl --kubeconfig $kube_file describe node $node"
        echo "rebooted $node after $((SECONDS - (deadline - timeout)))s: boot ID $before -> $after" >&2
        return 0
        ;;
      Failed | Aborted)
        message=$(kubectl -n "$namespace" get hostoperation "$name" --output json | jq -r '
          (.status.conditions // [])[] | select(.type == "Executed") | "\(.reason): \(.message)"')
        die "operation $ref ended $phase: $message
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect"
        ;;
    esac
    (( SECONDS < deadline )) || die "the reboot of $node did not finish within ${timeout}s (operation $ref is ${phase:-unknown}).
  Look at it: mise run lab:status; or wait longer: PK_LAB_DAY2_TIMEOUT=2400 mise run lab:day2"
    sleep 10
  done
}

# Reboots a worker, then a control plane. A lab without workers skips the
# first; every lab has a control plane.
day2_reboot() {
  local lab_dir=$1 gen=$2 timeout=$3
  local cluster_name proposer=$lab_dir/admin.kubeconfig worker cp override=""
  cluster_name=$(lab_value "$gen" TALOS_CLUSTER)
  worker=$(running_node worker)
  if [[ -n $worker ]]; then
    day2_reboot_node "$lab_dir" "$proposer" "$worker" "" "$timeout"
  else
    note "no running worker; only a control plane is rebooted"
  fi
  cp=$(running_node controlplane)
  [[ -n $cp ]] || die "no control plane runs on a Provisioned host. See where the lab stands: mise run lab:status"
  if (( $(control_plane_count "$cluster_name") == 1 )); then
    override=$(guard_lift "cluster $cluster_name has a single control plane")
  fi
  day2_reboot_node "$lab_dir" "$proposer" "$cp" "$override" "$timeout"
}

# The day-2 rounds that run on the lab as it converged, in an order where
# each leaves the cluster whole for the next: reboots, then a config change
# that must not reboot. The rounds that need another lab have their own verbs:
# upgrade (a lab on an older Talos), scale (five machines), backup-restore
# (one machine, its etcd wiped) and observe (a maintenance window).
day2() {
  local lab_dir=$1 gen=$2 timeout=$3 rollout_timeout=$4
  require_cluster "$lab_dir"
  kubeconfig_fetch "$(lab_value "$gen" TALOS_CLUSTER)" "$lab_dir/first.kubeconfig" "$lab_dir/first.talosconfig" \
    || die "the workload cluster has published no kubeconfig yet. Converge the lab first: mise run lab:wait"
  day2_reboot "$lab_dir" "$gen" "$timeout"
  day2_config_change "$lab_dir" "$gen" "$rollout_timeout"
}

# ---------------------------------------------------------------- day 2: scale

# The etcd members of the lab cluster as node-1 sees them, one line each:
# "<hostname> <learner true|false>". node-1 stays in the cluster through the
# whole scale round, so it is always there to ask.
etcd_members() {
  local lab_dir=$1
  talosctl --talosconfig "$lab_dir/first.talosconfig" --nodes 10.77.0.11 etcd members 2>/dev/null \
    | awk 'NR > 1 { print $3, $NF }'
}

# Prints the number of nodes in the workload cluster: every one, and Ready.
workload_nodes() {
  local lab_dir=$1
  kubectl --kubeconfig "$lab_dir/first.kubeconfig" --request-timeout=5s get nodes --output json 2>/dev/null | jq -r '
    "\(.items | length) \([.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length)"'
}

# Approves what the operator proposes until the cluster has the etcd voters,
# nodes and Available hosts asked for, checking the etcd rules on every turn:
# never more than one learner (control planes join one at a time) and never
# fewer than min_voters voting members. A failed operation ends the wait.
day2_until() {
  local lab_dir=$1 timeout=$2 voters=$3 nodes=$4 min_voters=$5 what=$6
  local members learners have total ready pending failed line last="" deadline=$((SECONDS + timeout))
  step "$what: waiting up to ${timeout}s for $voters etcd voter(s) and $nodes Ready node(s)"
  while true; do
    approve_pending >/dev/null || true
    members=$(etcd_members "$lab_dir") || members=""
    if [[ -n $members ]]; then
      learners=$(awk '$2 == "true"' <<<"$members" | wc -l)
      have=$(awk '$2 != "true"' <<<"$members" | wc -l)
      (( learners <= 1 )) || die "$what: etcd has $learners learners at once; control planes must join one at a time:
$members"
      (( have >= min_voters )) || die "$what: etcd fell to $have voting member(s), below $min_voters:
$members"
    else
      learners=-1 have=-1
    fi
    read -r total ready < <(workload_nodes "$lab_dir" || echo "-1 -1")
    # An operator that does not answer can have an operation that waits.
    pending=$(pending_operations) || pending=unknown
    if (( learners == 0 && have == voters && total == nodes && ready == nodes )) && [[ -z $pending ]]; then
      echo "  done after $((SECONDS - (deadline - timeout)))s: $have etcd voter(s), $ready Ready node(s)" >&2
      return 0
    fi
    line="etcd: $have voter(s), $learners learner(s); nodes: $ready of $total Ready; $(progress "$lab_dir/first.kubeconfig" 2>/dev/null || echo "the lab cluster does not answer")"
    if [[ $line != "$last" ]]; then
      echo "  [$(date '+%F %T %Z')] $line" >&2
      last=$line
    fi
    failed=$(failed_operations 2>/dev/null || true)
    [[ -z $failed ]] || die "$what: something failed and waits for a person:
$failed
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect"
    (( SECONDS < deadline )) || die "$what did not finish within ${timeout}s. Last state: $line
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect"
    sleep 15
  done
}

# Fails unless every listed Host is Available, unclaimed and not marked as
# holding an old node: a removal returns its machine reset, not just off.
hosts_returned() {
  local what=$1
  shift
  local host phase mark
  for host in "$@"; do
    phase=$(host_phase "$host") || phase=""
    mark=$(kubectl get host "$host" --output json | jq -r '.metadata.annotations["metal.platform-kit.org/disk-not-wiped"] // empty')
    [[ $phase == Available && -z $mark ]] || die "$what: Host $host is ${phase:-unknown}${mark:+ and marked not wiped ($mark)}; a removed node's machine should come back reset.
  Look at it: mise run lab:status"
  done
}

# Approves the operations of one Host until it is Available again: the
# release of a machine whose claim moved elsewhere.
release_host() {
  local host=$1 timeout=$2 what=$3
  local deadline=$((SECONDS + timeout))
  step "$what: releasing Host $host"
  until [[ $(host_phase "$host" || true) == Available ]]; do
    approve_pending "$host" >/dev/null || true
    (( SECONDS < deadline )) || die "$what: Host $host was not released within ${timeout}s.
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect"
    sleep 10
  done
}

# The scale round, on a converged lab of three control planes and two
# workers (PK_LAB_NODES=3cp+2w): control planes 3 -> 1 -> 3, one worker
# removed, a control plane replaced on the freed worker machine, and back to
# one control plane. Like wait, it stands in for the person who approves.
day2_scale() {
  local lab_dir=$1 gen=$2 timeout=$3
  local cluster admin size h2 h3 h5
  require_cluster "$lab_dir"
  cluster=$(lab_value "$gen" TALOS_CLUSTER)
  # Creating a claim that names a node, and moving a claim to another
  # machine, are an admin's decisions (the claim policy): scale and replace
  # run as a member of the admin group, as a site's admin would.
  admin=$lab_dir/admin.kubeconfig
  size="$(lab_value "$gen" CONTROL_PLANES)cp+$(lab_value "$gen" WORKERS)w"
  [[ $size == 3cp+2w ]] \
    || die "the scale round needs the lab at three control planes and two workers.
  Bring it up so: mise run lab:down && mise run lab:reset && PK_LAB_NODES=3cp+2w mise run lab:up && mise run lab:wait"
  kubeconfig_fetch "$cluster" "$lab_dir/first.kubeconfig" "$lab_dir/first.talosconfig" \
    || die "TalosCluster $cluster has published no kubeconfig yet. Install it first: mise run lab:wait"
  h2=$(claim_host default node-2)
  h3=$(claim_host default node-3)
  h5=$(claim_host default node-5)
  [[ -n $h2 && -n $h3 && -n $h5 ]] || die "the claims node-2, node-3 and node-5 should each hold a Host. Install the lab first: mise run lab:wait"

  # Two of three control planes leave: on the way etcd has two members, an
  # even count the operator refuses without the acknowledgement.
  step "scale $cluster to 1 control plane"
  KUBECONFIG=$admin "$PK_METAL" scale "$cluster" --control-planes 1 --workers 2 --apply --ack-etcd-risk "lab scale round" >&2
  day2_until "$lab_dir" "$timeout" 1 3 1 "scale to 1 control plane"
  hosts_returned "scale to 1 control plane" "$h2" "$h3"

  # The same TalosNodes come back on their own machines (scale pairs a node
  # with the host of the asset of its name), one control plane at a time.
  step "scale $cluster to 3 control planes"
  KUBECONFIG=$admin "$PK_METAL" scale "$cluster" --control-planes 3 --workers 2 --apply >&2
  day2_until "$lab_dir" "$timeout" 3 5 1 "scale to 3 control planes"

  step "remove worker node-5"
  KUBECONFIG=$admin "$PK_METAL" scale "$cluster" --control-planes 3 --workers 1 --apply >&2
  day2_until "$lab_dir" "$timeout" 3 4 3 "remove a worker"
  hosts_returned "remove a worker" "$h5"

  # node-2 moves to the machine node-5 had. Its etcd member goes before it
  # joins again under the same name, so etcd is at two voters in between,
  # never fewer. Its TalosNode names its disk and link by the old machine's
  # serial and MAC: once the old machine is released they are edited to the
  # new one's, as a person replacing failed hardware would. A boot proposed
  # before the edit is withdrawn by the operator and proposed again.
  step "replace control plane node-2 onto Host $h5"
  KUBECONFIG=$admin "$PK_METAL" replace node-2 --host "$h5" --ack-etcd-risk "lab scale round" >&2
  release_host "$h2" "$timeout" "replace a control plane"
  kubectl --kubeconfig "$admin" patch talosnode node-2 --type json --patch '[
    {"op": "add", "path": "/metadata/annotations/metal.platform-kit.org~1requested-by", "value": "lab-admin"},
    {"op": "replace", "path": "/spec/installDiskSelector/serial", "value": "pklab-disk-5"},
    {"op": "replace", "path": "/spec/network/links/0/hardwareAddr", "value": "52:54:00:77:00:15"}]' >&2
  day2_until "$lab_dir" "$timeout" 3 4 2 "replace a control plane"
  [[ $(claim_host default node-2) == "$h5" ]] || die "replace: claim node-2 should hold Host $h5 now, it holds $(claim_host default node-2)"
  hosts_returned "replace a control plane" "$h2"

  step "scale $cluster back to 1 control plane"
  KUBECONFIG=$admin "$PK_METAL" scale "$cluster" --control-planes 1 --workers 1 --apply --ack-etcd-risk "lab scale round" >&2
  day2_until "$lab_dir" "$timeout" 1 2 1 "scale back to 1 control plane"
  hosts_returned "scale back to 1 control plane" "$h3" "$h5"
  echo "the scale round finished: $cluster has 1 control plane and 1 worker" >&2
}

# ---------------------------------------------------------------- day 2: rollouts

# Prints the spec with another Talos release, for a lab that starts on an
# older one so that upgrade has something to upgrade. The copy lives in
# the lab directory; the committed spec stays as it is.
spec_at_talos() {
  local spec=$1 version=$2 lab_dir=$3 out
  [[ $version =~ ^v1\.[0-9]+\.[0-9]+$ ]] || die "PK_LAB_TALOS=$version is not a Talos release like v1.14.5"
  [[ -r $spec ]] || die "the lab spec $spec is not readable. Point PK_LAB_SPEC at one, or unset it to use lab.yaml"
  mkdir -p "$lab_dir"
  out=$lab_dir/spec.talos-$version.yaml
  PK_LAB_TALOS=$version yq '.cluster.talosVersion = strenv(PK_LAB_TALOS)' "$spec" >"$out" \
    || die "could not write $out with Talos $version"
  echo "$out"
}

# Prints the name of the newest unfinished rollout of a kind for a cluster.
rollout_open() {
  local cluster_name=$1 kind=$2
  kubectl get talosrollouts --output json | jq -r --arg c "$cluster_name" --arg k "$kind" '
    [.items[]
     | select(.spec.clusterRef.name == $c and .spec.kind == $k and (.spec.abort // false) == false)
     | select(any((.status.conditions // [])[]; .type == "Complete" and .status != "Unknown") | not)]
    | sort_by(.metadata.creationTimestamp) | last | .metadata.name // empty'
}

# Prints "<type>=<status>/<reason>" for the rollout conditions that steer the
# unattended run, one per line.
rollout_conditions() {
  kubectl get talosrollout "$1" --output json | jq -r '
    (.status.conditions // [])[] | "\(.type)=\(.status)/\(.reason)"'
}

# Waits for the operator to propose a rollout of a kind whose plan covers
# every node (Planned=True), and prints its name. A node that has just
# rebooted holds the plan until its dry run answers, and pk-metal rollout
# approve refuses the plan until then.
rollout_wait_proposed() {
  local cluster_name=$1 kind=$2 timeout=$3
  local name planned deadline=$((SECONDS + timeout))
  while true; do
    name=$(rollout_open "$cluster_name" "$kind") || name=""
    if [[ -n $name ]]; then
      planned=$(kubectl get talosrollout "$name" --output json | jq -r '
        if (.status.planHash // "") == "" then "no"
        else ([(.status.conditions // [])[] | select(.type == "Planned") | .status] | first // "no")
        end')
      if [[ $planned == True ]]; then
        echo "$name"
        return 0
      fi
    fi
    (( SECONDS < deadline )) || die "the operator proposed no fully planned $kind rollout for cluster $cluster_name within ${timeout}s.
  See its conditions: kubectl --kubeconfig $KUBECONFIG get taloscluster $cluster_name -o yaml; and the nodes': kubectl --kubeconfig $KUBECONFIG get talosnodes -o wide"
    sleep 10
  done
}

# Stands in for the person through a whole rollout: approves its plan with
# pk-metal rollout approve, checks the first node during the pause after it,
# resumes, and waits until the rollout is Complete. The outcome is what is
# checked: Complete=True, every step Succeeded.
rollout_through() {
  local lab_dir=$1 name=$2 timeout=$3
  local conditions cluster single lift op resumed=0 line last="" deadline=$((SECONDS + timeout)) count look_until
  step "rollout $name: approve, check the first node, resume, wait (up to ${timeout}s)"
  "$PK_METAL" rollout show "$name" >&2
  "$PK_METAL" rollout approve --yes "$name" >&2
  cluster=$(kubectl get talosrollout "$name" --output jsonpath='{.spec.clusterRef.name}')
  single=0
  [[ $(control_plane_count "$cluster") != 1 ]] || single=1
  (( ! single )) || lift=$(guard_lift "cluster $cluster has a single control plane")
  while true; do
    if (( single )); then
      # A cluster with one control plane has no etcd majority while that
      # node restarts, so the cluster guard holds its step and says so
      # (reason ClusterDisruption). The override is what a person gives
      # here (the cluster guard page of the docs site), as the reboot round does; the
      # lab gives it only to an operation the guard actually holds.
      while IFS= read -r op; do
        [[ -n $op ]] || continue
        kubectl -n "$NAMESPACE" annotate hostoperation "$op" "metal.platform-kit.org/override-cluster-guard=$lift" >&2
      done < <(kubectl -n "$NAMESPACE" get hostoperations --selector "os.platform-kit.org/rollout=$name" --output json | jq -r '
        .items[]
        | select((.metadata.annotations // {})["metal.platform-kit.org/override-cluster-guard"] == null)
        | select(any(.status.conditions[]?; .type == "Executed" and .reason == "ClusterDisruption"))
        | .metadata.name')
    fi
    conditions=$(rollout_conditions "$name")
    if grep -qx 'Complete=True/Succeeded' <<<"$conditions"; then
      kubectl get talosrollout "$name" --output json | jq -e '
        [.status.steps[] | select(.state != "Succeeded")] | length == 0' >/dev/null \
        || die "rollout $name says Complete but not every step succeeded:
$("$PK_METAL" rollout show "$name")"
      echo "rollout $name complete after $((SECONDS - (deadline - timeout)))s" >&2
      return 0
    fi
    if grep -q '^Complete=False/' <<<"$conditions"; then
      die "rollout $name did not complete:
$("$PK_METAL" rollout show "$name")
  The failed operation says why: kubectl --kubeconfig $KUBECONFIG -n $NAMESPACE get hostoperations -l os.platform-kit.org/rollout=$name"
    fi
    if (( resumed == 0 )) && grep -qx 'Paused=True/PausedAfterFirstNode' <<<"$conditions"; then
      # The pause is the moment a person looks at the first node. The run
      # looks at what the lab can see: every workload node is Ready. It
      # gives that two minutes: the pause comes as soon as the first node is
      # back, and a single control plane's API server, just restarted, can
      # miss one 5s request, or a host its phase, for a moment.
      look_until=$((SECONDS + 120))
      count=$(kubectl get talosnodes --output json | jq '.items | length')
      until cluster_converged "$count" "$lab_dir/first.kubeconfig" "$count"; do
        (( SECONDS < look_until )) || die "rollout $name paused after its first node, but not every workload node is Ready:
$(kubectl --kubeconfig "$lab_dir/first.kubeconfig" get nodes 2>&1)
$(kubectl get hosts 2>&1)"
        sleep 5
      done
      "$PK_METAL" rollout resume "$name" >&2
      resumed=1
    fi
    line=$(kubectl get talosrollout "$name" --output json | jq -r '
      [(.status.steps // [])[] | .state] | group_by(.) | map("\(length) \(.[0])") | join(", ")')
    if [[ $line != "$last" ]]; then
      echo "  [$(date '+%F %T %Z')] steps: ${line:-none yet}" >&2
      last=$line
    fi
    (( SECONDS < deadline )) || die "rollout $name did not finish within ${timeout}s:
$("$PK_METAL" rollout show "$name")
  collect the evidence: mise run lab:collect"
    sleep 15
  done
}

# Prints "<node> <boot id>" for every workload node.
boot_ids() {
  local kube_file=$1
  kubectl --kubeconfig "$kube_file" get nodes --output json | jq -r '
    .items[] | "\(.metadata.name) \(.status.nodeInfo.bootID)"' | sort
}

# Prints one line for each TalosNode that the operator does not see on a
# Talos release: "<node> runs <release>".
nodes_not_on_release() {
  local release=$1
  kubectl get talosnodes --output json | jq -r --arg v "$release" '
    .items[] | select(.status.version != $v) | "\(.metadata.name) runs \(.status.version // "an unknown release")"'
}

# Waits until the operator sees each TalosNode on a Talos release. The field
# status.version is what the operator saw on its last check-in. It is empty
# while a machine does not answer, and a machine can refuse a connection for
# a moment after the reboot of an upgrade. So one read immediately after the
# rollout is not the proof. A machine that stays on a different release, or
# that does not answer, fails after the wait.
wait_release() {
  local release=$1 timeout=$2 other
  local deadline=$((SECONDS + timeout))
  while true; do
    # A read that fails is not a proof. The loop reads again.
    if other=$(nodes_not_on_release "$release") && [[ -z $other ]]; then
      return 0
    fi
    (( SECONDS < deadline )) || return 1
    sleep 5
  done
}

# Day 2: a Talos upgrade through a rollout. The lab must have come up on an
# older release (PK_LAB_TALOS); this upgrades it to the release the spec
# names, with pk-metal upgrade, and checks that every machine runs it after.
day2_upgrade() {
  local lab_dir=$1 gen=$2 timeout=$3 spec=$4
  local cluster_name target current name
  require_cluster "$lab_dir"
  cluster_name=$(lab_value "$gen" TALOS_CLUSTER)
  target=$(yq -r '.cluster.talosVersion' "$spec")
  current=$(kubectl get taloscluster "$cluster_name" --output jsonpath='{.spec.talosVersion}')
  [[ $current != "$target" ]] || die "cluster $cluster_name already asks for Talos $target, the release $spec names.
  Bring the lab up on an older release first, for example:
    mise run lab:down && mise run lab:reset && PK_LAB_TALOS=v1.14.5 mise run lab:up && mise run lab:wait"
  step "day 2: upgrade cluster $cluster_name from Talos $current to $target"
  # pk-metal upgrade names its caller as the requester of the rollout, and
  # the lab forbids an approval by the requester: lab-admin asks, the kind
  # admin approves.
  KUBECONFIG=$lab_dir/admin.kubeconfig "$PK_METAL" upgrade --wait 5m talos "$cluster_name" "$target" >&2
  name=$(rollout_wait_proposed "$cluster_name" TalosUpgrade 300)
  rollout_through "$lab_dir" "$name" "$timeout"
  wait_release "$target" 180 || die "rollout $name completed, but not every node runs Talos $target:
$(nodes_not_on_release "$target" || echo "the kind cluster does not answer")"
  echo "every node runs Talos $target" >&2
}

# Prints the workload nodes that lack the label of the day 2 change.
nodes_without_day2_label() {
  local kubeconfig=$1 stamp=$2
  kubectl --kubeconfig "$kubeconfig" get nodes --output json | jq -r --arg s "$stamp" '
    .items[] | select(.metadata.labels["lab.platform-kit.org/day2"] != $s) | .metadata.name'
}

# Prints the nodes that the plan of a rollout names.
rollout_plan_nodes() {
  kubectl get talosrollout "$1" --output json | jq -r '.status.plan[] | .node // empty'
}

# Day 2: a config change that needs no reboot. A node label is added to every
# TalosNode; the operator sees the drift in its dry run and proposes a Config
# rollout. The check: the label is on every Kubernetes node, every TalosNode
# is in sync again, and no machine rebooted.
#
# A plan holds the nodes whose change the operator saw when it made the plan.
# For a node whose change it saw later, the operator proposes one more
# rollout. The round runs each of them, as a person does who reads
# `pk-metal rollout list`.
day2_config_change() {
  local lab_dir=$1 gen=$2 timeout=$3
  local cluster_name stamp before after node nodes count name missing planned unchanged done_rollouts=0
  require_cluster "$lab_dir"
  cluster_name=$(lab_value "$gen" TALOS_CLUSTER)
  kubeconfig_fetch "$cluster_name" "$lab_dir/first.kubeconfig" "$lab_dir/first.talosconfig" \
    || die "TalosCluster $cluster_name has published no kubeconfig yet. Let the lab converge first: mise run lab:wait"
  [[ -z $(rollout_open "$cluster_name" Config) ]] || die "a Config rollout for $cluster_name is open already: bin/pk-metal --kubeconfig $KUBECONFIG rollout list"
  stamp=$(date +%s)
  before=$(boot_ids "$lab_dir/first.kubeconfig")
  step "day 2: label every node lab.platform-kit.org/day2=$stamp (a change that needs no reboot)"
  nodes=$(kubectl get talosnodes --output json | jq -r --arg c "$cluster_name" '
    .items[] | select(.spec.clusterRef.name == $c) | .metadata.name')
  [[ -n $nodes ]] || die "cluster $cluster_name has no TalosNode"
  count=$(wc -l <<<"$nodes")
  while read -r node; do
    # lab-admin asks for the change (the requested-by policy wants its
    # name in the same request), so that the kind admin may approve the
    # rollout it causes.
    kubectl --kubeconfig "$lab_dir/admin.kubeconfig" patch talosnode "$node" --type merge \
      --patch "{\"metadata\":{\"annotations\":{\"metal.platform-kit.org/requested-by\":\"lab-admin\"}},\"spec\":{\"labels\":{\"lab.platform-kit.org/day2\":\"$stamp\"}}}" >&2
  done <<<"$nodes"
  while true; do
    name=$(rollout_wait_proposed "$cluster_name" Config 600)
    kubectl get talosrollout "$name" --output json | jq -e '[.status.plan[] | select(.rebootRequired)] | length == 0' >/dev/null \
      || die "the operator planned a reboot for a label change:
$("$PK_METAL" rollout show "$name")"
    rollout_through "$lab_dir" "$name" "$timeout"
    done_rollouts=$((done_rollouts + 1))
    missing=$(nodes_without_day2_label "$lab_dir/first.kubeconfig" "$stamp") \
      || die "rollout $name completed, but the workload cluster does not answer: kubectl --kubeconfig $lab_dir/first.kubeconfig get nodes"
    [[ -n $missing ]] || break
    # A step that succeeded has put the label on its node.
    planned=$(rollout_plan_nodes "$name") || die "rollout $name completed, but the kind cluster does not answer"
    unchanged=$(grep -Fxf <(printf '%s\n' "$planned") <<<"$missing" || true)
    [[ -z $unchanged ]] || die "rollout $name completed, but these nodes of its plan lack the label lab.platform-kit.org/day2=$stamp: $(xargs <<<"$unchanged")"
    (( done_rollouts < count )) || die "$done_rollouts Config rollouts completed, but these nodes lack the label lab.platform-kit.org/day2=$stamp: $(xargs <<<"$missing")"
    echo "rollout $name had no step for $(xargs <<<"$missing"). Wait for the rollout that the operator proposes for the remaining change." >&2
  done
  after=$(boot_ids "$lab_dir/first.kubeconfig")
  [[ $before == "$after" ]] || die "a machine rebooted during a change that needs no reboot. Boot ids before:
$before
after:
$after"
  echo "every node carries lab.platform-kit.org/day2=$stamp, and no machine rebooted" >&2
}

# ---------------------------------------------------------------- observe

# The operator's /metrics, the way a scraper reads them: over HTTPS, with the
# token of a service account that may get /metrics (config/lab binds
# pk-metal-lab-scraper). The API server's service proxy cannot do this: it
# drops the caller's token. The connection runs through a port-forward, so the
# lab still reaches nothing in the cluster directly. The certificate is the
# one the manager makes for itself at start, so it is not verified.
metrics_text() {
  local token log pf port i out rc
  token=$(kubectl --namespace "$NAMESPACE" create token pk-metal-lab-scraper --duration 10m) || return 1
  log=$(mktemp)
  kubectl --namespace "$NAMESPACE" port-forward --address 127.0.0.1 service/pk-metal-metrics :8080 >"$log" 2>&1 &
  pf=$!
  port=
  for ((i = 0; i < 50; i++)); do
    port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$log" | head -n 1)
    [[ -n $port ]] && break
    kill -0 "$pf" 2>/dev/null || break
    sleep 0.2
  done
  if [[ -z $port ]]; then
    kill "$pf" 2>/dev/null || true
    wait "$pf" 2>/dev/null || true
    cat "$log" >&2
    rm -f "$log"
    return 1
  fi
  rc=0
  out=$(curl --silent --show-error --fail --insecure --max-time 30 --noproxy 127.0.0.1 \
    --header "Authorization: Bearer $token" "https://127.0.0.1:$port/metrics") || rc=$?
  kill "$pf" 2>/dev/null || true
  wait "$pf" 2>/dev/null || true
  rm -f "$log"
  ((rc == 0)) || return "$rc"
  printf '%s\n' "$out"
}

# Checks the views a person and a monitoring system have of a converged lab.
# Every check names what it expected; the first miss stops the run.
observe_views() {
  local report metrics
  step "pk-metal status: every cluster available, every node Ready"
  # Exit 2 means something needs a person; the JSON is what is checked.
  report=$("$PK_METAL" status -o json) || true
  jq -e '.clusters | length > 0' <<<"$report" >/dev/null \
    || die "pk-metal status -o json lists no cluster. See it: mise run lab:status"
  jq -e '[.clusters[] | select(.available != "ClusterAvailable")] | length == 0' <<<"$report" >/dev/null \
    || die "a cluster is not available: $(jq -c '[.clusters[] | {name, available, message}]' <<<"$report")"
  jq -e '[.nodes[] | select(.ready != "Ready")] | length == 0' <<<"$report" >/dev/null \
    || die "a node is not Ready: $(jq -c '[.nodes[] | {name, ready, message}]' <<<"$report")"

  step "operator metrics: the domain series are served"
  metrics=$(metrics_text) || die "cannot read the operator's metrics from service pk-metal-metrics in namespace $NAMESPACE. Look at: kubectl --kubeconfig $KUBECONFIG --namespace $NAMESPACE logs deployment/$DEPLOYMENT; kubectl --kubeconfig $KUBECONFIG get clusterrolebinding pk-metal-lab-metrics-reader"
  local series
  for series in pk_metal_host_phase pk_metal_talosnode_ready pk_metal_taloscluster_available \
    pk_metal_bmc_reachable pk_metal_credentials_expiry_timestamp_seconds \
    pk_metal_credentials_issued_timestamp_seconds; do
    grep -q "^$series{" <<<"$metrics" || die "the operator's metrics have no $series"
  done
  grep -q '^pk_metal_taloscluster_available{.*} 1$' <<<"$metrics" \
    || die "pk_metal_taloscluster_available is not 1 for any cluster"
}

# Proposes a harmless operation (eject an empty virtual-media slot) on one
# host, as the operator would, behind a maintenance window that opens in
# $lead seconds, approves it, and checks that it waits for the window and
# then runs by itself.
observe_window() {
  local lead=$1
  local host endpoint slot opens closes op=lab-window-probe blocked phase started deadline
  host=$(kubectl get hosts --output jsonpath='{.items[0].metadata.name}')
  [[ -n $host ]] || die "the lab has no Host to try a maintenance window on"
  # After the install every slot is empty: ejecting one changes nothing.
  endpoint=$(kubectl get host "$host" --output jsonpath='{.status.managedBy[0].endpointRef.name}')
  slot=$(kubectl get managementendpoint "$endpoint" --output jsonpath='{.status.virtualMedia[0].id}')
  [[ -n $slot ]] || die "endpoint $endpoint of Host $host lists no virtual-media slot to probe with"
  opens=$(date --utc --date="@$(( $(date +%s) + lead ))" +%Y-%m-%dT%H:%M:%SZ)
  closes=$(date --utc --date="@$(( $(date +%s) + lead + 3600 ))" +%Y-%m-%dT%H:%M:%SZ)
  step "maintenance window: an approved operation on $host waits until $opens"
  kubectl apply -f - >&2 <<YAML
apiVersion: metal.platform-kit.org/v1alpha1
kind: MaintenanceWindow
metadata:
  name: lab-window-probe
spec:
  hostSelector:
    matchLabels: {}
  once:
    - start: "$opens"
      end: "$closes"
YAML
  kubectl -n "$NAMESPACE" delete hostoperation "$op" --ignore-not-found >&2
  # Proposed as the operator, so that the lab's own user may approve it: the
  # lab forbids an approval of one's own proposal (selfApproval: Forbidden).
  kubectl --as="system:serviceaccount:$NAMESPACE:$DEPLOYMENT" --as-group=pk-metal:admins \
    -n "$NAMESPACE" create -f - >&2 <<YAML
apiVersion: metal.platform-kit.org/v1alpha1
kind: HostOperation
metadata:
  name: $op
spec:
  hostRef: {name: $host}
  proposedBy: system:serviceaccount:$NAMESPACE:$DEPLOYMENT
  actions:
    - ejectMedia: {mediaId: "$slot"}
YAML
  "$PK_METAL" approve --yes -n "$NAMESPACE" "$op" >&2

  deadline=$((SECONDS + 60))
  until blocked=$(kubectl -n "$NAMESPACE" get hostoperation "$op" --output jsonpath='{.status.blockedOn}') \
    && [[ $blocked == OutsideMaintenanceWindow ]]; do
    (( SECONDS < deadline )) || die "operation $op was not held by the window (blockedOn: ${blocked:-none})"
    sleep 3
  done
  echo "held: $(kubectl -n "$NAMESPACE" get hostoperation "$op" \
    --output jsonpath='{.status.conditions[?(@.type=="Executed")].message}')" >&2

  deadline=$((SECONDS + lead + 300))
  until phase=$(kubectl -n "$NAMESPACE" get hostoperation "$op" --output jsonpath='{.status.phase}') \
    && [[ $phase == Succeeded || $phase == Failed ]]; do
    (( SECONDS < deadline )) || die "operation $op did not finish after the window opened (phase: ${phase:-none})"
    sleep 5
  done
  started=$(kubectl -n "$NAMESPACE" get hostoperation "$op" --output jsonpath='{.status.baseline.capturedAt}')
  echo "operation $op: $phase, started $started, window opened $opens" >&2
  [[ $phase == Succeeded ]] || die "operation $op failed after the window opened; see: kubectl --kubeconfig $KUBECONFIG -n $NAMESPACE describe hostoperation $op"
  [[ ! $started < $opens ]] || die "operation $op started at $started, before its window opened at $opens"
  kubectl delete maintenancewindow lab-window-probe >&2
  kubectl -n "$NAMESPACE" delete hostoperation "$op" >&2
}

observe() {
  local lab_dir=$1
  require_cluster "$lab_dir"
  observe_views
  observe_window 120
  echo "observe: status tables, metrics and the maintenance window behave" >&2
}

# ---------------------------------------------------------------- pivot

# After lab:pivot the lab kubeconfig names the first Talos cluster, and kind is
# gone. Bringing kind back with an operator in it would put two operators on
# the same machines.
pivoted_guard() {
  local lab_dir=$1
  [[ ! -e $lab_dir/$PIVOT_MARK ]] || die "the operator has moved to the first Talos cluster (mise run lab:pivot), and kind is gone.
  The disk of node-1 still holds the moved operator. Starting kind with an operator again
  would put two operators on the same machines. Take the lab down and wipe the disks first:
    mise run lab:down && mise run lab:reset"
}

# Runs the workstation's image registry: on 127.0.0.1 for the push, and on the
# lab bridge address for the machines. It holds nothing that is not rebuilt.
registry_up() {
  local registry=$1 port=${1##*:}
  step "image registry on $registry"
  if [[ $(docker inspect --format '{{.State.Running}}' "$REGISTRY_CONTAINER" 2>/dev/null) == true ]]; then
    echo "  runs, reusing it" >&2
    return 0
  fi
  docker rm --force --volumes "$REGISTRY_CONTAINER" >/dev/null 2>&1 || true
  docker run --detach --name "$REGISTRY_CONTAINER" \
    --publish "127.0.0.1:$port:5000" --publish "$registry:5000" "$REGISTRY_IMAGE" >&2 \
    || die "docker could not start the registry ($REGISTRY_IMAGE). Its message above says why.
  The lab network must be up for the address ${registry%:*}: mise run lab:up"
}

registry_down() {
  if have docker; then
    docker rm --force --volumes "$REGISTRY_CONTAINER" >/dev/null 2>&1 || true
  fi
}

# Builds the operator image, pushes it to the registry and prints the
# reference the first cluster pulls it by.
image_push() {
  local root=$1 registry=$2 image name
  step "operator image to $registry"
  image=$("$root/hack/image.sh" build)
  name=${image##*/}
  docker tag "$image" "localhost:${registry##*:}/$name" >&2
  docker push "localhost:${registry##*:}/$name" >&2 \
    || die "docker could not push $image to the registry. Is it running? docker ps --filter name=$REGISTRY_CONTAINER"
  echo "$registry/$name"
}

# The pivot round. The operator moves from kind onto the first Talos cluster
# with pk-metal pivot, kind is deleted, and from its new place the operator
# installs the second cluster. Rerun after a failure, it goes on from where it
# stopped: the move itself resumes, and once kind is gone only the second
# cluster is left to do.
pivot() {
  local root=$1 lab_dir=$2 gen=$3 cluster=$4 timeout=$5
  local first second registry ref media_node want_hosts want_nodes deadline=$((SECONDS + timeout))
  require_cluster "$lab_dir"
  [[ -n $(lab_value_or "$gen" WORKLOAD_CLUSTER "") ]] || die "the lab has no second cluster to install after the move.
  Bring it up with one: mise run lab:down && PK_LAB_WORKLOAD=1cp+0w mise run lab:up && mise run lab:wait"
  first=$(lab_value "$gen" TALOS_CLUSTER)
  second=$(lab_value "$gen" WORKLOAD_CLUSTER)
  registry=$(lab_value "$gen" REGISTRY)

  if [[ ! -e $lab_dir/$PIVOT_MARK ]]; then
    kubeconfig_fetch "$first" "$lab_dir/first.kubeconfig" "$lab_dir/first.talosconfig" \
      || die "TalosCluster $first has not published a kubeconfig, so there is nowhere to move to yet.
  Install it first: mise run lab:wait"
    registry_up "$registry"
    ref=$(image_push "$root" "$registry")
    # kube-proxy answers a NodePort on the node addresses, not on the VIP
    # (the first run was refused on 10.77.0.10:30443), so the BMCs fetch from
    # the first control-plane node.
    # A node that just turned Ready can still lack its role label or its
    # addresses for a moment, so look again for up to two minutes.
    local look_until=$((SECONDS + 120))
    while true; do
      media_node=$(kubectl --kubeconfig "$lab_dir/first.kubeconfig" get nodes \
        --selector node-role.kubernetes.io/control-plane --output json \
        | jq -r '[.items[].status.addresses[] | select(.type == "InternalIP") | .address][0] // empty') || media_node=""
      if [[ -n $media_node ]] || (( SECONDS >= look_until )); then
        break
      fi
      sleep 5
    done
    [[ -n $media_node ]] || die "TalosCluster $first lists no control-plane node address, so the BMCs would have no media address.
  Look at it: kubectl --kubeconfig $lab_dir/first.kubeconfig get nodes -o wide"
    step "pk-metal pivot to TalosCluster $first"
    # The lab's operator mounts the media store (config/lab), and the first
    # Talos cluster is bare: no StorageClass, so pivot would refuse to make
    # the claim there. --media-store=ephemeral mounts an emptyDir instead.
    # The manager downloads the installer images of the second cluster's
    # two-slot machines into it; a one-slot machine there would wait with
    # BuilderUnavailable, because the imager Jobs cannot write into the
    # manager's emptyDir.
    "$PK_METAL" pivot --to "$lab_dir/first.kubeconfig" --image "$ref" \
      --media-url "https://$media_node:30443" --media-store ephemeral --timeout 600s --yes >&2 \
      || die "the move did not finish. Its message above says what to do; rerun it with: mise run lab:pivot"
    step "deleting the kind cluster $cluster"
    kind delete cluster --name "$cluster" >&2
    cp "$lab_dir/first.kubeconfig" "$lab_dir/kubeconfig"
    chmod 600 "$lab_dir/kubeconfig"
    impersonating_kubeconfig "$lab_dir/kubeconfig" "$lab_dir/admin.kubeconfig" lab-admin
    echo "$first" >"$lab_dir/$PIVOT_MARK"
    echo "  the lab's kubeconfig names TalosCluster $first now" >&2
  fi

  step "TalosCluster $second, installed by the operator on $first"
  admin_apply "$gen/workload/"
  want_hosts=$(($(lab_value "$gen" NODES) + $(lab_value "$gen" WORKLOAD_NODES)))
  want_nodes=$(lab_value "$gen" WORKLOAD_NODES)
  # What is left of the time the round got: the move above used some of it.
  wait_converged "$second" "$lab_dir/second.kubeconfig" "$lab_dir/second.talosconfig" \
    "$want_hosts" "$want_nodes" $((deadline - SECONDS))
  cat >&2 <<EOF

The operator runs on TalosCluster $first and installed $second from there.
  the operator's cluster: $lab_dir/kubeconfig (also $lab_dir/first.kubeconfig)
  the second cluster:     $lab_dir/second.kubeconfig and $lab_dir/second.talosconfig
EOF
}

# ---------------------------------------------------------------- day 2: etcd backup and restore

# The backup volume (config/etcd-backup) on the running operator. The lab's
# deployment does not carry it, so that the default lab stays as it is; this
# adds the claim and patches the Deployment with the component's own patch.
backup_volume_up() {
  local root=$1
  local component
  component=$root/config/etcd-backup
  step "etcd backup volume"
  kubectl apply --server-side -f "$component/pvc.yaml" >&2
  if ! kubectl -n "$NAMESPACE" get deployment "$DEPLOYMENT" --output json \
    | jq -e '.spec.template.spec.containers[0].args // [] | any(startswith("--etcd-backup-dir="))' >/dev/null; then
    kubectl -n "$NAMESPACE" patch deployment "$DEPLOYMENT" --type json --patch-file "$component/manager.yaml" >&2
  fi
  kubectl -n "$NAMESPACE" rollout status "deployment/$DEPLOYMENT" --timeout=300s >&2
}

# An age identity for the lab's restorer, made once. The operator only ever
# sees the public key, which this prints.
age_identity() {
  local root=$1 file=$2
  if [[ ! -s $file ]]; then
    # age is a module of this repository, so go run takes its pinned version.
    (umask 077 && cd "$root" && go run filippo.io/age/cmd/age-keygen -o "$file") 2>/dev/null \
      || die "could not make an age identity with go run filippo.io/age/cmd/age-keygen. Check that Go works: go env"
  fi
  sed -n 's/^# public key: //p' "$file"
}

# Sets a marker ConfigMap in the workload cluster: one written before the
# snapshot must come back with the restore, one written after must not.
marker_set() {
  local kube_file=$1 name=$2
  kubectl --kubeconfig "$kube_file" --request-timeout=20s -n default create configmap "$name" \
    --from-literal=written="$(date -u +%FT%TZ)" --dry-run=client --output yaml \
    | kubectl --kubeconfig "$kube_file" --request-timeout=20s apply -f - >&2
}

marker_present() {
  local kube_file=$1 name=$2
  kubectl --kubeconfig "$kube_file" --request-timeout=10s -n default get configmap "$name" >/dev/null 2>&1
}

# Succeeds when the TalosCluster's Bootstrapped condition has this status
# and, if given, this reason.
bootstrapped_is() {
  local cluster_name=$1 status=$2 reason=${3:-}
  kubectl get taloscluster "$cluster_name" --output json | jq -e --arg s "$status" --arg r "$reason" '
    [.status.conditions[]? | select(.type == "Bootstrapped")][0]
    | . != null and .status == $s and ($r == "" or .reason == $r)' >/dev/null
}

# Copies one file off the backup volume, through a pod that mounts the claim
# as the manager's user (the volume is the operator's; nothing else reads it).
backup_volume_copy() {
  local key=$1 out=$2
  local node
  node=$(kubectl -n "$NAMESPACE" get pod --selector app.kubernetes.io/name=pk-metal,app.kubernetes.io/component=manager \
    --output jsonpath='{.items[0].spec.nodeName}')
  kubectl -n "$NAMESPACE" delete pod etcd-backup-reader --ignore-not-found --wait=true >&2
  kubectl apply -f - >&2 <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: etcd-backup-reader
  namespace: $NAMESPACE
spec:
  nodeName: $node
  restartPolicy: Never
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    seccompProfile: { type: RuntimeDefault }
  containers:
    - name: reader
      image: busybox:1.37
      command: ["sleep", "3600"]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities: { drop: ["ALL"] }
      volumeMounts:
        - { name: backups, mountPath: /backups, readOnly: true }
  volumes:
    - name: backups
      persistentVolumeClaim: { claimName: pk-metal-etcd-backups, readOnly: true }
EOF
  kubectl -n "$NAMESPACE" wait --for=condition=Ready pod/etcd-backup-reader --timeout=180s >&2
  kubectl -n "$NAMESPACE" exec etcd-backup-reader -- cat "/backups/$key" >"$out"
  kubectl -n "$NAMESPACE" delete pod etcd-backup-reader --wait=false >&2
  [[ -s $out ]] || die "copied nothing from /backups/$key on the backup volume (deployment $DEPLOYMENT). Look at it:
  kubectl --kubeconfig $KUBECONFIG -n $NAMESPACE get etcdsnapshots; mise run lab:collect"
}

# The total-loss round on the lab's first cluster: back it up to the backup
# volume, wipe the etcd data of every control plane, and restore it the way
# the docs site says (operate/day-2/restore-etcd), through pk-metal restore and an
# approved etcdRecover operation. The outcome is checked, not the steps: a
# marker written before the snapshot is back, one written after it is not,
# and the TalosCluster is Bootstrapped again.
day2_backup_restore() {
  local root=$1 lab_dir=$2 gen=$3 timeout=$4
  local dir=$lab_dir/backup-restore
  local cluster_name policy recipient snap key op addr addrs line last="" deadline=$((SECONDS + timeout))
  require_cluster "$lab_dir"
  cluster_name=$(lab_value "$gen" TALOS_CLUSTER)
  kubeconfig_fetch "$cluster_name" "$lab_dir/first.kubeconfig" "$lab_dir/first.talosconfig" \
    || die "TalosCluster $cluster_name has not published a kubeconfig, so there is nothing to back up yet.
  Install it first: mise run lab:wait"
  mkdir -p "$dir"
  chmod 700 "$dir"
  policy=$cluster_name-dr

  backup_volume_up "$root"
  recipient=$(age_identity "$root" "$dir/identity.txt")
  [[ $recipient == age1* ]] || die "$dir/identity.txt has no public key line. Remove it and run again."

  step "EtcdBackupPolicy $policy, a snapshot, and markers around it"
  # Only a member of the admin group creates a backup policy
  # (config/policy/admin-guard.yaml): act as one.
  kubectl apply --server-side "${ADMIN_AS[@]}" -f - >&2 <<EOF
apiVersion: os.platform-kit.org/v1alpha1
kind: EtcdBackupPolicy
metadata:
  name: $policy
spec:
  clusterRef:
    name: $cluster_name
  interval: 24h
  sink:
    pvc: {}
  encryption:
    ageRecipients:
      - $recipient
EOF
  marker_set "$lab_dir/first.kubeconfig" dr-before
  "$PK_METAL" backup now "$policy" >&2 || die "the snapshot did not complete. Look at it: kubectl --kubeconfig $KUBECONFIG get etcdsnapshots; kubectl --kubeconfig $KUBECONFIG describe etcdbackuppolicy $policy"
  snap=$(kubectl get etcdsnapshots --selector "os.platform-kit.org/etcd-backup-policy=$policy" --output json \
    | jq -r '[.items[] | select(any(.status.conditions[]?; .type == "Verified" and .status == "True"))]
      | sort_by(.status.takenAt) | last | .metadata.name // empty')
  [[ -n $snap ]] || die "no verified snapshot of policy $policy. Look at it: kubectl --kubeconfig $KUBECONFIG get etcdsnapshots -o yaml"
  key=$(kubectl get etcdsnapshot "$snap" --output jsonpath='{.status.key}')
  "$PK_METAL" backup list "$cluster_name" >&2
  marker_set "$lab_dir/first.kubeconfig" dr-after

  step "losing etcd: wiping EPHEMERAL on every control plane of $cluster_name"
  addrs=$(kubectl get talosnodes --output json | jq -r --arg c "$cluster_name" '
    .items[] | select(.spec.clusterRef.name == $c and .spec.role == "controlplane") | .status.address // .spec.address // empty')
  [[ -n $addrs ]] || die "TalosCluster $cluster_name lists no control-plane address. Look at it: kubectl --kubeconfig $KUBECONFIG get talosnodes -o wide"
  for addr in $addrs; do
    talosctl --talosconfig "$lab_dir/first.talosconfig" --endpoints "$addr" --nodes "$addr" \
      reset --graceful=false --reboot --system-labels-to-wipe EPHEMERAL --wait=false >&2
  done
  while ! bootstrapped_is "$cluster_name" False EtcdDataLost; do
    (( SECONDS < deadline )) || die "TalosCluster $cluster_name did not report EtcdDataLost within ${timeout}s. Look at it:
  kubectl --kubeconfig $KUBECONFIG describe taloscluster $cluster_name"
    sleep 10
  done
  echo "  the operator sees the loss and does not bootstrap: $(kubectl get taloscluster "$cluster_name" \
    --output jsonpath='{.status.conditions[?(@.type=="Bootstrapped")].message}')" >&2

  step "restoring $snap"
  backup_volume_copy "$key" "$dir/snapshot.db.age"
  "$PK_METAL" backup decrypt --in "$dir/snapshot.db.age" --identity "$dir/identity.txt" >&2
  impersonating_kubeconfig "$lab_dir/kubeconfig" "$dir/restorer.kubeconfig" lab-restorer
  # The restore operations have fixed names and stay after they finish. The
  # plan refuses to propose over those of an earlier round, so delete them.
  kubectl -n "$NAMESPACE" delete hostoperations --selector "os.platform-kit.org/etcd-restore=$cluster_name" >&2
  # A control plane comes back from the reset some time after; until every
  # one answers, the plan may propose nothing. Proposing again keeps the
  # operation that an earlier pass proposed.
  while true; do
    KUBECONFIG=$dir/restorer.kubeconfig "$PK_METAL" restore plan --snapshot "$snap" --propose "$cluster_name" >&2 || true
    op=$(kubectl -n "$NAMESPACE" get hostoperations --selector "os.platform-kit.org/etcd-restore=$cluster_name" --output json \
      | jq -r '.items[] | select(any(.spec.actions[]?; .etcdRecover != null)) | .metadata.name' | head -n 1)
    [[ -z $op ]] || break
    (( SECONDS < deadline )) || die "pk-metal restore plan proposed no etcdRecover operation within ${timeout}s; its output above says why"
    sleep 15
  done
  # The lab's admin approves what lab-restorer proposed: two people.
  approve_pending >/dev/null
  until "$PK_METAL" restore upload "$NAMESPACE/$op" --identity "$dir/identity.txt" --in "$dir/snapshot.db.age" >&2; do
    (( SECONDS < deadline )) || die "the snapshot upload to $op did not succeed within ${timeout}s; its output above says why"
    approve_pending >/dev/null || true
    sleep 15
  done

  step "waiting for $op and for etcd"
  while true; do
    approve_pending >/dev/null || true
    line="$(kubectl -n "$NAMESPACE" get hostoperation "$op" --output jsonpath='{.status.phase}' 2>/dev/null): $(
      kubectl -n "$NAMESPACE" get hostoperation "$op" \
        --output jsonpath='{.status.conditions[?(@.type=="Executed")].message}' 2>/dev/null)"
    if [[ $line == Succeeded:* ]] && bootstrapped_is "$cluster_name" True \
      && marker_present "$lab_dir/first.kubeconfig" dr-before; then
      break
    fi
    [[ $line != Failed:* ]] || die "the restore operation $op failed: ${line#Failed: }
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect"
    if [[ $line != "$last" ]]; then
      echo "  [$(date '+%F %T %Z')] $op $line" >&2
      last=$line
    fi
    (( SECONDS < deadline )) || die "the restore did not finish within ${timeout}s. Last state: $op $line
  Look at it: mise run lab:status; collect the evidence: mise run lab:collect"
    sleep 15
  done
  ! marker_present "$lab_dir/first.kubeconfig" dr-after \
    || die "ConfigMap default/dr-after, written after the snapshot, is in the restored cluster: this is not the snapshot's state"
  echo "restored after $((SECONDS - (deadline - timeout)))s: $cluster_name is Bootstrapped from $snap; dr-before is back, dr-after is not" >&2
}

# Everything worth reading after a failed run, in one directory that is safe to
# publish: object dumps without Secret contents, logs, the machines' consoles.
# The secrets bundle, the kubeconfigs, the disks and the image cache stay out.
collect() {
  local lab_dir=$1
  local out=$lab_dir/diagnostics
  # The lab tool makes the directory new, and writes the state of the
  # network, the log of the fleet and the logs of the machines.
  tool collect

  if [[ -s $lab_dir/kubeconfig ]]; then
    "$PK_METAL" status >"$out/status.txt" 2>&1 || true
    kubectl get metal --all-namespaces --output wide >"$out/get.txt" 2>&1 || true
    kubectl get metal --all-namespaces --output yaml >"$out/objects.yaml" 2>&1 || true
    kubectl get events --all-namespaces --sort-by=.lastTimestamp >"$out/events.txt" 2>&1 || true
    kubectl -n "$NAMESPACE" describe deployment,pod,service,configmap,job,persistentvolumeclaim >"$out/operator-describe.txt" 2>&1 || true
    # Names and types only: a describe of a Secret shows sizes, never values.
    kubectl -n "$NAMESPACE" get secrets >"$out/secrets-list.txt" 2>&1 || true
    kubectl -n "$NAMESPACE" logs "deployment/$DEPLOYMENT" --all-containers --tail=-1 >"$out/operator.log" 2>&1 || true
    kubectl -n "$NAMESPACE" logs "deployment/$DEPLOYMENT" --all-containers --previous --tail=-1 >"$out/operator-previous.log" 2>&1 || true
    # The installer builds for one-slot BMCs. Their log never holds the
    # machine config: the build withholds the imager's output and prints a
    # redacted tail only when it fails.
    kubectl -n "$NAMESPACE" logs --selector app.kubernetes.io/component=imager --all-containers --prefix --tail=-1 >"$out/imager.log" 2>&1 || true
  fi
  if [[ -s $lab_dir/first.kubeconfig ]]; then
    kubectl --kubeconfig "$lab_dir/first.kubeconfig" --request-timeout=10s get nodes,pods --all-namespaces --output wide >"$out/first.txt" 2>&1 || true
  fi
  echo "diagnostics in $out" >&2
}

down() {
  local lab_dir=$1
  # The lab tool stops the fleet, deletes the kind cluster and removes the
  # network.
  tool down
  registry_down
  rm -f "$lab_dir/first.kubeconfig" "$lab_dir/first.talosconfig" \
    "$lab_dir/second.kubeconfig" "$lab_dir/second.talosconfig" \
    "$lab_dir/admin.kubeconfig" "${OLD_CLUSTER_FILES[@]/#/$lab_dir/}"
  # The pivot mark stays: after a pivot the disks still hold the moved
  # operator, and only reset, which wipes them, lets the next up start.
  echo "kept: the secrets bundle of the cluster" >&2
}

# forget_clusters removes what the lab keeps about the clusters on its disks:
# the marks of a moved operator and an older release, and the kubeconfigs and
# talosconfigs of the workload clusters. After a wipe no cluster answers them,
# and lab:top would dial an API address no machine holds. The tasks that need
# them fetch them again once a cluster publishes them.
forget_clusters() {
  local lab_dir=$1
  rm -f "$lab_dir/$PIVOT_MARK" "$lab_dir/$TALOS_MARK" \
    "$lab_dir/first.kubeconfig" "$lab_dir/first.talosconfig" \
    "$lab_dir/second.kubeconfig" "$lab_dir/second.talosconfig" \
    "${OLD_CLUSTER_FILES[@]/#/$lab_dir/}"
}

reset() {
  local lab_dir=$1
  tool reset
  forget_clusters "$lab_dir"
}

main() {
  local verb=${1:-} nodes
  [[ -z ${PK_LAB_TALOS:-} ]] || SPEC=$(spec_at_talos "$TARGET_SPEC" "$PK_LAB_TALOS" "$LAB_DIR")
  # The verbs that work on what up rendered last.
  case "$verb" in
    network | deploy | fleet | manifests | kubeconfig | wait | day2 | scale | pivot | backup-restore | upgrade | collect | reset)
      require_rendered
      ;;
  esac
  case "$verb" in
    doctor) doctor "$ROOT" "$LAB_DIR" "$SPEC" "$SIZE" "$WORKLOAD" "$MIN_FREE_GIB" "$KIND_CONFIG" ;;
    render) render ;;
    up) up "$ROOT" "$LAB_DIR" "$SPEC" "$SIZE" "$WORKLOAD" "$GEN" "$CLUSTER" "$MIN_FREE_GIB" "$KIND_CONFIG" "${PK_LAB_TALOS:-}" ;;
    network) tool up network ;;
    cluster)
      pivoted_guard "$LAB_DIR"
      operator_cluster_up "$LAB_DIR"
      ;;
    deploy)
      pivoted_guard "$LAB_DIR"
      require_cluster "$LAB_DIR"
      deploy "$ROOT" "$LAB_DIR" "$GEN" "$CLUSTER"
      ;;
    fleet) tool up fleet ;;
    manifests)
      require_cluster "$LAB_DIR"
      manifests_apply "$GEN"
      ;;
    apply)
      require_cluster "$LAB_DIR"
      shift
      if (( $# == 0 )); then
        require_rendered
        manifests_apply "$GEN"
      else
        admin_apply "$@"
      fi
      ;;
    status) status "$LAB_DIR" ;;
    approve) approve "$LAB_DIR" ;;
    kubeconfig) kubeconfig "$LAB_DIR" "$(lab_value "$GEN" TALOS_CLUSTER)" ;;
    wait)
      require_cluster "$LAB_DIR"
      nodes=$(lab_value "$GEN" NODES)
      wait_converged "$(lab_value "$GEN" TALOS_CLUSTER)" "$LAB_DIR/first.kubeconfig" "$LAB_DIR/first.talosconfig" \
        "$nodes" "$nodes" "$WAIT_TIMEOUT"
      ;;
    release)
      (( $# == 2 )) || die "name one claim, e.g.: mise run lab:release default/node-3"
      release "$LAB_DIR" "$2" "$RELEASE_TIMEOUT"
      ;;
    day2) day2 "$LAB_DIR" "$GEN" "$DAY2_TIMEOUT" "$ROLLOUT_TIMEOUT" ;;
    scale) day2_scale "$LAB_DIR" "$GEN" "$WAIT_TIMEOUT" ;;
    observe) observe "$LAB_DIR" ;;
    pivot) pivot "$ROOT" "$LAB_DIR" "$GEN" "$CLUSTER" "$WAIT_TIMEOUT" ;;
    backup-restore) day2_backup_restore "$ROOT" "$LAB_DIR" "$GEN" "$WAIT_TIMEOUT" ;;
    upgrade) day2_upgrade "$LAB_DIR" "$GEN" "$ROLLOUT_TIMEOUT" "$TARGET_SPEC" ;;
    collect) collect "$LAB_DIR" ;;
    down) down "$LAB_DIR" ;;
    reset) reset "$LAB_DIR" ;;
    -h | --help | help) usage ;;
    *)
      usage
      exit 1
      ;;
  esac
}

main "$@"
