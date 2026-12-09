# Copyright 2024 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the 'License');
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an 'AS IS' BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

#!/bin/bash

set -uo pipefail

function loudecho() {
  echo "###"
  echo "## ${1}"
  echo "#"
}

# Runs a command and logs how long it took. The command must not run in a condition
# (such as `"$@" || status=$?`), because that would turn off set -e inside it.
function timed() {
  local description=${1}
  shift
  local start=${SECONDS}
  "$@"
  local status=$?
  loudecho "${description} complete, time used: $((SECONDS - start)) seconds"
  return ${status}
}

function install_driver() {
  if [[ ${DEPLOY_METHOD} == "helm" ]]; then
    HELM_ARGS=(upgrade --install aws-ebs-csi-driver
      "${BASE_DIR}/../../charts/aws-ebs-csi-driver"
      --namespace kube-system
      --set node.enableWindows="${WINDOWS}"
      --set node.windowsHostProcess="${WINDOWS_HOSTPROCESS}"
      --set image.pullPolicy="Always"
      --set controller.userAgentExtra="dev"
      --timeout 10m0s
      --wait
      --kubeconfig "${KUBECONFIG}")
    # Only set k8sTagClusterId from CLUSTER_NAME if HELM_EXTRA_FLAGS or
    # HELM_OVERRIDE_K8S_TAG_CLUSTER_ID doesn't override it, so test configurations
    # (e.g., param-sets.sh) can set their own cluster ID via a values file.
    if [[ "${HELM_EXTRA_FLAGS:-}" != *k8sTagClusterId* ]] && [[ -z "${HELM_OVERRIDE_K8S_TAG_CLUSTER_ID:-}" ]]; then
      HELM_ARGS+=(--set controller.k8sTagClusterId="${CLUSTER_NAME}")
    fi
    if [ -n "${HELM_VALUES_FILE:-}" ]; then
      HELM_ARGS+=(-f "${HELM_VALUES_FILE}")
    fi
    if [ -z "${HELM_USE_DEFAULT_IMAGE+x}" ]; then
      HELM_ARGS+=(--set image.repository="${IMAGE_NAME}")
      HELM_ARGS+=(--set image.tag="${IMAGE_TAG}")
    fi
    eval "EXPANDED_HELM_EXTRA_FLAGS=$HELM_EXTRA_FLAGS"
    if [[ -n "$EXPANDED_HELM_EXTRA_FLAGS" ]]; then
      HELM_ARGS+=("${EXPANDED_HELM_EXTRA_FLAGS}")
    fi
    set -x
    "${BIN}/helm" "${HELM_ARGS[@]}"
    set +x
  elif [[ ${DEPLOY_METHOD} == "kustomize" ]]; then
    set -x
    kubectl --kubeconfig "${KUBECONFIG}" apply -k "${BASE_DIR}/kustomize"
    kubectl --kubeconfig "${KUBECONFIG}" --namespace kube-system wait --timeout 10m0s --for "condition=ready" pod -l "app.kubernetes.io/name=aws-ebs-csi-driver"
    set +x
  fi
}

function uninstall_driver() {
  if [[ ${DEPLOY_METHOD} == "helm" ]]; then
    ${BIN}/helm uninstall "aws-ebs-csi-driver" --namespace kube-system --kubeconfig "${KUBECONFIG}"
  elif [[ ${DEPLOY_METHOD} == "kustomize" ]]; then
    kubectl --kubeconfig "${KUBECONFIG}" delete -k "${BASE_DIR}/kustomize"
  fi
}

# Starts the defragsvc fault injection. See hack/e2e/windows-defragsvc/daemonset.yaml.
function start_windows_defragsvc_injection() {
  sed "s|DEFRAGSVC_IMAGE|${IMAGE_NAME}:${IMAGE_TAG}|" "${BASE_DIR}/windows-defragsvc/daemonset.yaml" |
    kubectl --kubeconfig "${KUBECONFIG}" apply -f -
  kubectl --kubeconfig "${KUBECONFIG}" --namespace kube-system rollout status daemonset/windows-defragsvc --timeout=10m
}

# Writes, per Windows node, when defragsvc started and stopped, and each failed
# Windows storage management call with its HRESULT.
function collect_windows_defragsvc_events() {
  local script pod node out
  script=$(
    cat <<'EOF'
$events = @(Get-WinEvent -ErrorAction SilentlyContinue -FilterHashtable @{LogName='System'; ProviderName='Service Control Manager'; Id=7036} | Where-Object { $_.Message -match 'Optimize drives' }) + @(Get-WinEvent -ErrorAction SilentlyContinue -FilterHashtable @{LogName='Microsoft-Windows-StorageManagement/Operational'; Id=4,2020}); $events | Sort-Object TimeCreated, RecordId | ForEach-Object { $t = $_.TimeCreated.ToUniversalTime().ToString('o'); if ($_.Id -eq 7036) { '{0} {1}' -f $t, $_.Message } elseif ($_.Id -eq 2020) { '{0} StorageWMI HRESULT 0x{1:X8}' -f $t, [int]$_.Properties[1].Value } else { '{0} {1} failed with StorageWMI {2}' -f $t, $_.Properties[1].Value, $_.Properties[2].Value } }
EOF
  )
  while read -r pod node; do
    out="${REPORT_DIR}/windows-defragsvc-${node}.txt"
    kubectl --kubeconfig "${KUBECONFIG}" --namespace kube-system logs "${pod}" >"${out}" 2>&1 || true
    kubectl --kubeconfig "${KUBECONFIG}" --namespace kube-system exec "${pod}" -- \
      'C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe' -NoProfile -Command "${script}" >>"${out}" 2>&1 || true
  done < <(kubectl --kubeconfig "${KUBECONFIG}" --namespace kube-system get pods -l app=windows-defragsvc \
    -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.nodeName}{"\n"}{end}')
  kubectl --kubeconfig "${KUBECONFIG}" --namespace kube-system delete daemonset windows-defragsvc --ignore-not-found || true
}
