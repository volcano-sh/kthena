#!/bin/bash

# Copyright The Volcano Authors.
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

# Install the real agent CLIs used by session-sticky e2e.
# Harness commands are installed into E2E_HARNESS_PREFIX/bin.

set -euo pipefail

E2E_HARNESS_PREFIX=${E2E_HARNESS_PREFIX:-${HOME}/.local}
CODEX_VERSION=${CODEX_VERSION:-0.173.0}
CLAUDE_VERSION=${CLAUDE_VERSION:-2.1.353}
DSH_VERSION=${DSH_VERSION:-0.2.2-rc.5}

bin_dir="${E2E_HARNESS_PREFIX}/bin"
export PATH="${bin_dir}:${PATH}"

have_cmd() {
    command -v "$1" >/dev/null 2>&1 || [ -x "${bin_dir}/$1" ]
}

node_meets_requirement() {
    command -v node >/dev/null 2>&1 || return 1
    node -e '
        const [major, minor, patch] = process.versions.node.split(".").map(Number);
        const ok = major > 24 || (major === 24 && (minor > 9 || (minor === 9 && patch >= 0)));
        process.exit(ok ? 0 : 1);
    '
}

if have_cmd codex && have_cmd claude && have_cmd dsh; then
    echo "Agent harnesses already available:"
    echo "  codex: $(command -v codex || echo "${bin_dir}/codex")"
    echo "  claude: $(command -v claude || echo "${bin_dir}/claude")"
    echo "  dsh: $(command -v dsh || echo "${bin_dir}/dsh")"
    exit 0
fi

if ! command -v npm >/dev/null 2>&1; then
    echo "npm is required to install agent harnesses" >&2
    exit 1
fi
if ! node_meets_requirement; then
    echo "Node.js >= 24.9.0 is required to install and run dsh; found: $(command -v node >/dev/null 2>&1 && node -v || echo missing)" >&2
    exit 1
fi

mkdir -p "${bin_dir}"
echo "Installing agent harnesses into ${E2E_HARNESS_PREFIX}"
npm install -g --prefix "${E2E_HARNESS_PREFIX}" \
    "@openai/codex@${CODEX_VERSION}" \
    "@anthropic-ai/claude-code@${CLAUDE_VERSION}" \
    "@deepseek-ai/dsh@${DSH_VERSION}"

hash -r
for cmd in codex claude dsh; do
    if ! have_cmd "${cmd}"; then
        echo "${cmd} is missing after install; expected it under ${bin_dir}" >&2
        exit 1
    fi
    echo "  ${cmd}: $(command -v "${cmd}" || echo "${bin_dir}/${cmd}")"
done
