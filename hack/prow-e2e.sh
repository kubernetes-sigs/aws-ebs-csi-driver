#!/bin/bash

# Copyright 2023 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# This script runs tests in CI by creating a cluster, running the tests,
# cleaning up (regardless of test success/failure), and passing out the result

# Prevent race conditions by frontloading tool download
# TODO: Find a way to lock pip installs to prevent pip concurrency bugs from hurting us
make bin/aws bin/jq bin/yq || exit 1

case ${1} in
test-e2e-functional)
  aws service-quotas get-requested-service-quota-change --request-id 99aa1b3cec6a4ffe9334f1f62334b782WpTScD8i --region us-west-2
  aws service-quotas get-service-quota --service-code elasticloadbalancing --quota-code L-69A177A2 --region us-west-2
  TEST="functional"
  ;;
test-e2e-disruptive)
  TEST="disruptive"
  ;;
test-e2e-external)
  TEST="external"
  ;;
test-e2e-external-fips)
  TEST="external-fips"
  ;;
test-e2e-external-arm64)
  TEST="external"
  export IMAGE_ARCH="arm64"
  export INSTANCE_TYPE="m7g.medium"
  export AMI_PARAMETER="/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
  ;;
test-e2e-external-eks)
  TEST="external"
  export CLUSTER_TYPE="eksctl"
  ;;
test-e2e-external-eks-oldest)
  TEST="external"
  export CLUSTER_TYPE="eksctl"
  OLDEST_EKS_VERSION=$(aws eks describe-cluster-versions \
    --region "${AWS_REGION:-us-west-2}" \
    --cluster-type eks \
    --output json |
    bin/jq -r '[.clusterVersions[]
            | select(.versionStatus == "STANDARD_SUPPORT" or .versionStatus == "EXTENDED_SUPPORT")
            | .clusterVersion]
           | sort_by(split(".") | map(tonumber))
           | .[0] // empty')
  if [[ -z "${OLDEST_EKS_VERSION}" ]]; then
    echo "Failed to resolve the oldest supported EKS Kubernetes version from the EKS API" >&2
    exit 1
  fi
  export K8S_VERSION_EKSCTL="${OLDEST_EKS_VERSION}"
  ;;
test-e2e-external-eks-bottlerocket)
  TEST="external-eks-bottlerocket"
  export CLUSTER_TYPE="eksctl"
  export AMI_FAMILY="Bottlerocket"
  ;;
test-e2e-external-eks-windows)
  TEST="external-windows"
  export CLUSTER_TYPE="eksctl"
  export WINDOWS="true"
  ;;
test-e2e-external-eks-windows-fips)
  TEST="external-windows-fips"
  export CLUSTER_TYPE="eksctl"
  export WINDOWS="true"
  ;;
test-e2e-external-windows-hostprocess)
  TEST="external-windows-hostprocess"
  export CLUSTER_TYPE="eksctl"
  export WINDOWS="true"
  export WINDOWS_HOSTPROCESS="true"
  ;;
test-e2e-external-kustomize)
  TEST="external-kustomize"
  ;;
test-helm-chart)
  TEST="helm-ct"
  export INSTANCE_TYPE="c5.2xlarge"
  ;;
test-e2e-parameters)
  TEST="parameters-all"
  ;;
*)
  echo "Unknown e2e test ${1}" >&2
  exit 1
  ;;
esac
exit 2

export CLUSTER_NAME="e2e-${BUILD_ID:-${RANDOM}}.k8s.local"
# Use S3 bucket created for CI
export KOPS_BUCKET=${KOPS_BUCKET:-"k8s-kops-csi-shared-e2e"}
# Always use us-west-2 in CI, no matter where the local client is
export AWS_REGION=us-west-2

# Check if the PR being tested changed the Chart version. If it did, we assume this is a
# master branch cherry-pick PR, and test the published image instead of building one.
function chart_version_changed() {
  [[ ${JOB_TYPE:-} == presubmit && ${PULL_BASE_REF:-} == master && -n ${PULL_BASE_SHA:-} ]] || return 1

  local chart=charts/aws-ebs-csi-driver/Chart.yaml
  local version base_chart base_version
  version=$(bin/yq -er '.version' "${chart}") || return 1
  base_chart=$(git show "${PULL_BASE_SHA}:${chart}") || return 1
  base_version=$(bin/yq -er '.version' - <<<"${base_chart}") || return 1
  [[ ${version} != "${base_version}" ]]
}

function wait_for_published_image() {
  local image
  make bin/helm || return 1
  image=$(
    set -o pipefail
    bin/helm template ebs-csi charts/aws-ebs-csi-driver --show-only templates/controller.yaml |
      bin/yq -er 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "ebs-plugin").image'
  ) || return 1

  echo "Waiting up to one hour for ${image} to become available"
  # Keep timeout in the background job's process group so cleanup can stop it.
  exec timeout --verbose --kill-after=10s 1h bash -c '
    until docker manifest inspect "$1" >/dev/null 2>&1; do
      sleep 30
    done
  ' -- "${image}"
}

# Enable bash job control so we can reliably kill running jobs if Prow aborts.
set -m
function cleanup() {
  trap '' TERM
  for PID in $(jobs -pr); do
    kill -KILL -- "-${PID}" 2>/dev/null || true
  done
  wait
  make cluster/delete
}

# If Prow aborts, try to cleanup so we don't leave a dangling cluster.
trap 'cleanup; exit 1' TERM

make cluster/create &
PIDS[1]=$!
if chart_version_changed; then
  echo "Detected master branch release PR - using published image!"
  export HELM_USE_DEFAULT_IMAGE=true
  wait_for_published_image &
else
  make cluster/image &
fi
PIDS[2]=$!
# Installing kubetest2 takes surprisingly long and blocks make e2e/${TEST}
# Thus, to speed up CI, preinstall it while creating the cluster/image
make bin/kubetest2 &
PIDS[3]=$!
# Likewise, compile tests/e2e for the tests that run it with ginkgo, so ginkgo finds a
# warm build cache
case ${TEST} in
functional | disruptive | parameters-all)
  go -C tests/e2e test -c -o /dev/null . || true &
  PIDS[4]=$!
  ;;
esac

for PID in "${PIDS[@]}"; do
  wait $PID || E2E_PASSED=1
done

if [[ $E2E_PASSED -eq 0 ]]; then
  make e2e/${TEST} &
  wait $!
  E2E_PASSED=$?
fi
cleanup || E2E_PASSED=1

echo "E2E_PASSED: ${E2E_PASSED}"
if [[ $E2E_PASSED -ne 0 ]]; then
  echo "FAIL!"
  exit 1
else
  echo "SUCCESS!"
fi
