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

# Install Codex, Claude Code, and DeepSeek Harness for session-sticky e2e.
# Binaries are installed into ${E2E_HARNESS_PREFIX}/bin.

set -euo pipefail

E2E_HARNESS_PREFIX=${E2E_HARNESS_PREFIX:-${HOME}/.local}
bin_dir="${E2E_HARNESS_PREFIX}/bin"

if [ -x "${bin_dir}/codex" ] && [ -x "${bin_dir}/claude" ] && [ -x "${bin_dir}/dsh" ]; then
    echo "Agent harnesses already installed in ${bin_dir}"
    exit 0
fi

command -v npm >/dev/null 2>&1 || { echo "npm is required to install agent harnesses" >&2; exit 1; }
command -v node >/dev/null 2>&1 || { echo "Node.js >= 24.9.0 is required to install dsh" >&2; exit 1; }
node -e '
    const [major, minor] = process.versions.node.split(".").map(Number);
    process.exit(major > 24 || (major === 24 && minor >= 9) ? 0 : 1);
' || { echo "Node.js >= 24.9.0 is required to install dsh; found: $(node -v)" >&2; exit 1; }

mkdir -p "${bin_dir}"
echo "Installing agent harnesses into ${E2E_HARNESS_PREFIX}"
npm install -g --prefix "${E2E_HARNESS_PREFIX}" \
    "@openai/codex@0.173.0" \
    "@anthropic-ai/claude-code@2.1.353" \
    "@deepseek-ai/dsh@0.2.2-rc.5"

for cmd in codex claude dsh; do
    [ -x "${bin_dir}/${cmd}" ] || { echo "${cmd} is missing after install" >&2; exit 1; }
done
