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
