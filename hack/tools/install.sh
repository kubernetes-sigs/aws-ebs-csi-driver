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

set -euo pipefail

readonly PKG_ROOT="$(git rev-parse --show-toplevel)"

# https://github.com/aws/aws-cli/tags
AWSCLI_VERSION="2.44.11"
# https://github.com/google/go-containerregistry
CRANE_VERSION="v0.22.1"
# https://github.com/helm/chart-testing
CT_VERSION="v3.15.0"
# https://github.com/eksctl-io/eksctl
EKSCTL_VERSION="v0.234.0"
# https://github.com/onsi/ginkgo
GINKGO_VERSION="v2.41.1"
# https://github.com/golangci/golangci-lint
GOLANGCI_LINT_VERSION="v2.16.0"
# https://github.com/hairyhenderson/gomplate
GOMPLATE_VERSION="v5.3.3"
# https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck
GOVULNCHECK_VERSION="v1.11.0"
# https://github.com/helm/helm
HELM_VERSION="v4.3.3"
# https://github.com/jqlang/jq
JQ_VERSION="1.8.2"
# https://github.com/kubernetes/kops
# Commit is preferred over version if non-empty, and can
# be used to test new Kubernetes releases earlier
KOPS_VERSION="v1.37.0"
KOPS_COMMIT=""
# https://pkg.go.dev/sigs.k8s.io/kubetest2?tab=versions
KUBETEST2_VERSION="v0.0.0-20261019132922-bd4ea193f2b2"
# https://pkg.go.dev/sigs.k8s.io/kustomize/kustomize/v5
KUSTOMIZE_VERSION="v5.8.3"
# https://github.com/golang/mock
MOCKGEN_VERSION="v1.6.0"
# https://github.com/kubernetes/release
RELEASE_NOTES_VERSION="v0.24.1"
# https://github.com/mvdan/sh
SHFMT_VERSION="v3.15.0"
# https://github.com/aquasecurity/trivy
TRIVY_VERSION="v0.77.0"
# https://pypi.org/project/yamale/
YAMALE_VERSION="6.1.0"
# https://pypi.org/project/yamllint/
YAMLLINT_VERSION="1.38.0"
# https://github.com/mikefarah/yq
YQ_VERSION="v4.55.1"

OS="$(go env GOHOSTOS)"
ARCH="$(go env GOHOSTARCH)"

# Installation helpers

function install_binary() {
  INSTALL_PATH="${1}"
  DOWNLOAD_URL="${2}"
  BINARY_NAME="${3}"

  curl --location "${DOWNLOAD_URL}" --output "${INSTALL_PATH}/${BINARY_NAME}"
  chmod +x "${INSTALL_PATH}/${BINARY_NAME}"
}

function install_go() {
  INSTALL_PATH="${1}"
  PACKAGE="${2}"

  export GOBIN="${INSTALL_PATH}"
  go install "${PACKAGE}"
}

function install_pip() {
  INSTALL_PATH="${1}"
  PACKAGE="${2}"
  COMMAND="${3}"

  source "${INSTALL_PATH}/venv/bin/activate"
  python3 -m pip install --require-hashes -r ${PACKAGE}
  cp "$(dirname "${0}")/python-runner.sh" "${INSTALL_PATH}/${COMMAND}"
}

function install_tar_binary() {
  INSTALL_PATH="${1}"
  DOWNLOAD_URL="${2}"
  BINARY_PATH="${3}"
  BINARY_NAME="${4:-$(basename "${BINARY_PATH}")}"

  if [ "${DOWNLOAD_URL##*.}" = "gz" ]; then
    TAR_EXTRA_FLAGS="-z"
  elif [ "${DOWNLOAD_URL##*.}" = "xz" ]; then
    TAR_EXTRA_FLAGS="-J"
  else
    TAR_EXTRA_FLAGS=""
  fi

  # Extract the single binary to stdout and redirect it to the destination,
  # rather than using GNU tar's --transform to rename in place. The release
  # build image (gcb-docker-gcloud) ships BusyBox tar, which supports neither
  # --transform nor --touch; -O (extract to stdout) is portable across both.
  curl --location "${DOWNLOAD_URL}" | tar "$TAR_EXTRA_FLAGS" --extract -O "${BINARY_PATH}" >"${INSTALL_PATH}/${BINARY_NAME}"
  chmod +x "${INSTALL_PATH}/${BINARY_NAME}"
}

# Tool-specific installers

function install_aws() {
  INSTALL_PATH="${1}"
  TEMP_PATH="$(mktemp -d)"

  curl --location "https://awscli.amazonaws.com/awscli-exe-${OS}-x86_64-${AWSCLI_VERSION}.zip" --output "${TEMP_PATH}/awscli.zip"
  unzip -q "${TEMP_PATH}/awscli.zip" -d "${TEMP_PATH}"
  # Must cleanup (if it exists) or else installer will error with "Found preexisting AWS CLI installation"
  rm -rf "${INSTALL_PATH}/aws-cli" "${INSTALL_PATH}/aws"
  "${TEMP_PATH}/aws/install" --install-dir "${INSTALL_PATH}/aws-cli" --bin-dir "${INSTALL_PATH}"
  rm -rf "${TEMP_PATH}"
}

function install_crane() {
  INSTALL_PATH="${1}"

  install_go "${INSTALL_PATH}" "github.com/google/go-containerregistry/cmd/crane@${CRANE_VERSION}"
}

function install_ct() {
  INSTALL_PATH="${1}"

  install_tar_binary "${INSTALL_PATH}" "https://github.com/helm/chart-testing/releases/download/${CT_VERSION}/chart-testing_${CT_VERSION:1}_${OS}_${ARCH}.tar.gz" "ct"
  install_pip "${INSTALL_PATH}" "${PKG_ROOT}/hack/tools/yamale-requirements.in" "yamale"
  install_pip "${INSTALL_PATH}" "${PKG_ROOT}/hack/tools/yamllint-requirements.in" "yamllint"
}

function install_eksctl() {
  INSTALL_PATH="${1}"

  install_tar_binary "${INSTALL_PATH}" "https://github.com/eksctl-io/eksctl/releases/download/${EKSCTL_VERSION}/eksctl_${OS^}_${ARCH}.tar.gz" "eksctl"
}

function install_ginkgo() {
  INSTALL_PATH="${1}"

  install_go "${INSTALL_PATH}" "github.com/onsi/ginkgo/v2/ginkgo@${GINKGO_VERSION}"
}

function install_golangci-lint() {
  INSTALL_PATH="${1}"

  # golangci-lint recommends against installing with `go install`: https://golangci-lint.run/usage/install/#install-from-source
  install_tar_binary "${INSTALL_PATH}" "https://github.com/golangci/golangci-lint/releases/download/${GOLANGCI_LINT_VERSION}/golangci-lint-${GOLANGCI_LINT_VERSION:1}-${OS}-${ARCH}.tar.gz" "golangci-lint-${GOLANGCI_LINT_VERSION:1}-${OS}-${ARCH}/golangci-lint"
}

function install_gomplate() {
  INSTALL_PATH="${1}"

  # gomplate includes library from no longer existing domain inet.af, and thus cannot be installed via go install
  # install the released binary from GitHub releases instead
  install_binary "${INSTALL_PATH}" "https://github.com/hairyhenderson/gomplate/releases/download/${GOMPLATE_VERSION}/gomplate_${OS}-${ARCH}" "gomplate"
}

function install_govulncheck() {
  INSTALL_PATH="${1}"

  install_go "${INSTALL_PATH}" "golang.org/x/vuln/cmd/govulncheck@${GOVULNCHECK_VERSION}"
}

function install_helm() {
  INSTALL_PATH="${1}"

  install_tar_binary "${INSTALL_PATH}" "https://get.helm.sh/helm-${HELM_VERSION}-${OS}-${ARCH}.tar.gz" "${OS}-${ARCH}/helm" ".helm"
  cp "$(dirname "${0}")/helm-runner.sh" "${INSTALL_PATH}/helm"
}

function install_jq() {
  local platform="${OS}"
  if [[ "${platform}" == darwin ]]; then
    platform=macos
  fi

  install_binary "$1" "https://github.com/jqlang/jq/releases/download/jq-${JQ_VERSION}/jq-${platform}-${ARCH}" "jq"
}

function install_kops() {
  INSTALL_PATH="${1}"

  # If KOPS_COMMIT is set and non-empty, install from source using the commit
  # Otherwise, install using pre-built binary from GitHub releases
  if [ -z "${KOPS_COMMIT:+x}" ]; then
    install_binary "${INSTALL_PATH}" "https://github.com/kubernetes/kops/releases/download/${KOPS_VERSION}/kops-${OS}-${ARCH}" "kops"
  else
    # Lower max processes to avoid being OOM-killed
    GOMAXPROCS=1 install_go "${INSTALL_PATH}" "k8s.io/kops/cmd/kops@${KOPS_COMMIT}"
  fi
}

function install_kubetest2() {
  INSTALL_PATH="${1}"

  install_go "${INSTALL_PATH}" "sigs.k8s.io/kubetest2/...@${KUBETEST2_VERSION}"
}

function install_kustomize() {
  INSTALL_PATH="${1}"

  install_go "${INSTALL_PATH}" "sigs.k8s.io/kustomize/kustomize/v5@${KUSTOMIZE_VERSION}"
}

function install_mockgen() {
  INSTALL_PATH="${1}"

  install_go "${INSTALL_PATH}" "github.com/golang/mock/mockgen@${MOCKGEN_VERSION}"
}

function install_release-notes() {
  INSTALL_PATH="${1}"

  install_go "${INSTALL_PATH}" "k8s.io/release/cmd/release-notes@${RELEASE_NOTES_VERSION}"
}

function install_shfmt() {
  INSTALL_PATH="${1}"

  install_go "${INSTALL_PATH}" "mvdan.cc/sh/v3/cmd/shfmt@${SHFMT_VERSION}"
}

function install_yq() {
  INSTALL_PATH="${1}"

  install_binary "${INSTALL_PATH}" "https://github.com/mikefarah/yq/releases/download/${YQ_VERSION}/yq_${OS}_${ARCH}" "yq"
}

function install_trivy() {
  INSTALL_PATH="${1}"

  case "${OS}" in
  linux) TRIVY_OS="Linux" ;;
  darwin) TRIVY_OS="macOS" ;;
  esac
  case "${ARCH}" in
  amd64) TRIVY_ARCH="64bit" ;;
  arm64) TRIVY_ARCH="ARM64" ;;
  esac

  install_tar_binary "${INSTALL_PATH}" "https://github.com/aquasecurity/trivy/releases/download/${TRIVY_VERSION}/trivy_${TRIVY_VERSION:1}_${TRIVY_OS}-${TRIVY_ARCH}.tar.gz" "trivy"
}

# Utility functions

function create_environment() {
  INSTALL_PATH="${1}"

  if command -v "python3"; then
    PYTHON_CMD="python3"
  else
    PYTHON_CMD="python"
  fi
  VIRTUAL_ENV_DISABLE_PROMPT=1 "${PYTHON_CMD}" -m venv "${INSTALL_PATH}/venv"
}

function install_tool() {
  INSTALL_PATH="${1}"
  TOOL="${2}"

  "install_${TOOL}" "${INSTALL_PATH}"
}

# Script dispatcher

if [ ! -d "${TOOLS_PATH}/venv" ]; then
  create_environment "${TOOLS_PATH}"
fi
install_tool "${TOOLS_PATH}" "${1}"
