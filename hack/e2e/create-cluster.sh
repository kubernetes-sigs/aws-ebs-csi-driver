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

# This script creates a cluster for use of running the e2e tests
# CLUSTER_NAME and CLUSTER_TYPE are expected to be specified by the caller
# All other environment variables have default values (see config.sh) but
# many can be overridden on demand if needed

set -euo pipefail

BASE_DIR="$(dirname "$(realpath "${BASH_SOURCE[0]}")")"
BIN="${BASE_DIR}/../../bin"

source "${BASE_DIR}/config.sh"
source "${BASE_DIR}/util.sh"
source "${BASE_DIR}/kops/kops.sh"
source "${BASE_DIR}/eksctl/eksctl.sh"

if [[ "${WINDOWS}" == "true" ]] && [[ "${CLUSTER_TYPE}" == "kops" ]]; then
  echo "Error: Windows clusters are not supported with kops. Please set CLUSTER_TYPE=eksctl when WINDOWS=true" >&2
  exit 1
fi
if [[ ${CLUSTER_TYPE} != kops && ${CLUSTER_TYPE} != eksctl ]]; then
  echo "Cluster type ${CLUSTER_TYPE} is invalid, must be kops or eksctl" >&2
  exit 1
fi

function shared_vpc_config() {
  local zones stack details template
  zones=$(tr ',' '\n' <<<"${ZONES}" | LC_ALL=C sort -u | paste -sd, -)
  stack="ebs-csi-e2e-network-$(md5sum <<<"${zones}" | cut -c1-12)"
  local aws=("${BIN}/aws" cloudformation --region "${AWS_REGION}")
  local describe=(describe-stacks --stack-name "${stack}" --query 'Stacks[0]' --output json)

  if ! details=$("${aws[@]}" "${describe[@]}" 2>&1); then
    if [[ ${details} != *"Stack with id ${stack} does not exist"* ]]; then
      echo "${details}" >&2
      return 1
    fi
    template=$(ZONES="${zones}" "${BIN}/gomplate" -f "${BASE_DIR}/shared-vpc.yaml") || return 1
    if ! details=$("${aws[@]}" create-stack --stack-name "${stack}" --template-body "${template}" \
      --tags Key=Purpose,Value=EBS-CSI-E2E-Shared-Network Key=Shared,Value=Ignore Key=Janitor,Value=Ignore \
      --on-failure DELETE 2>&1); then
      if [[ ${details} != *"(AlreadyExistsException)"* ]]; then
        echo "${details}" >&2
        return 1
      fi
    fi
    details='{}'
  fi

  if ! "${BIN}/jq" -e '.StackStatus | IN("CREATE_COMPLETE", "UPDATE_COMPLETE", "UPDATE_ROLLBACK_COMPLETE")' <<<"${details}" >/dev/null; then
    echo "Waiting for shared VPC stack ${stack}" >&2
    "${aws[@]}" wait stack-create-complete --stack-name "${stack}" || return 1
    details=$("${aws[@]}" "${describe[@]}") || return 1
  fi

  "${BIN}/jq" -ce --arg zones "${zones}" '
    (.Outputs | map({key: .OutputKey, value: .OutputValue}) | from_entries) as $outputs
    | ($zones | split(",") | to_entries) as $zones
    | def subnets($prefix):
        [$zones[] | {key: .value, value: {id: $outputs[$prefix + (.key | tostring)]}}] | from_entries;
      {id: $outputs.Vpc, subnets: {private: subnets("PrivateSubnet"), public: subnets("PublicSubnet")}}
    | if .id == null or any(.subnets[][].id; . == null)
      then error("Missing shared VPC stack outputs")
      else .
      end
  ' <<<"${details}"
}

SHARED_VPC_CONFIG=""
if [[ "${CLUSTER_TYPE}" == kops || -z "${OUTPOST_ARN}" ]]; then
  SHARED_VPC_CONFIG=$(shared_vpc_config)
fi
export SHARED_VPC_CONFIG

if [[ "${CLUSTER_TYPE}" == "kops" ]]; then
  BUCKET_CHECK=$("${BIN}/aws" s3api head-bucket --region us-east-1 --bucket "${KOPS_BUCKET}" 2>&1 || true)
  if grep -q "Forbidden" <<<"${BUCKET_CHECK}"; then
    echo "Kops requires a S3 bucket in order to store the state" >&2
    echo "This script is attempting to use a bucket called \`${KOPS_BUCKET}\`" >&2
    echo "That bucket already exists and you do not have access to it" >&2
    echo "You can change the bucket by setting the environment variable \$KOPS_BUCKET" >&2
    exit 1
  fi
  if grep -q "Not Found" <<<"${BUCKET_CHECK}"; then
    "${BIN}/aws" s3api create-bucket --region us-east-1 --bucket "${KOPS_BUCKET}" --acl private >/dev/null
  fi

  timed "Cluster creation" kops_create_cluster \
    "$CLUSTER_NAME" \
    "${BIN}/kops" \
    "$ZONES" \
    "$NODE_COUNT" \
    "$INSTANCE_TYPE" \
    "$AMI_ID" \
    "$K8S_VERSION_KOPS" \
    "$CLUSTER_FILE" \
    "$KUBECONFIG" \
    "${BASE_DIR}/kops/patch-cluster.yaml" \
    "${BASE_DIR}/kops/patch-node.yaml" \
    "s3://${KOPS_BUCKET}" \
    "${BIN}/gomplate" \
    "${BIN}/yq"
else
  timed "Cluster creation" eksctl_create_cluster \
    "$CLUSTER_NAME" \
    "${BIN}/eksctl" \
    "${BIN}/gomplate" \
    "$AWS_REGION" \
    "$ZONES" \
    "$INSTANCE_TYPE" \
    "$K8S_VERSION_EKSCTL" \
    "$CLUSTER_FILE" \
    "$KUBECONFIG" \
    "$WINDOWS" \
    "${BASE_DIR}/eksctl/vpc-resource-controller-configmap.yaml" \
    "${BASE_DIR}/eksctl/cluster.yaml" \
    "${OUTPOST_ARN}" \
    "${OUTPOST_INSTANCE_TYPE}" \
    "${AMI_FAMILY}" \
    "${LINUX_AMI}" \
    "${WINDOWS_AMI}"
fi

if [[ "$WINDOWS" == true ]]; then
  kubectl apply --kubeconfig "${KUBECONFIG}" -f "${BASE_DIR}/eksctl/vpc-resource-controller-configmap.yaml"
fi
