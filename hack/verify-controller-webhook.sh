#!/usr/bin/env bash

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

# Render the workload chart with Helm 3 and check webhook names with yq v4.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

check_webhook_service() {
    local expected=$1
    shift
    echo "Checking controller webhook Service: $expected"
    # Enabling eviction adds a fourth validating webhook to the three mutating ones.
    helm template demo charts/kthena --namespace demo-ns \
        --set networking.enabled=false \
        --set global.certManagementMode=cert-manager \
        --set workload.controllerManager.evictionWebhook.enabled=true "$@" |
        EXPECTED="$expected" yq eval-all -e '
            . as $doc ireduce ({}; .[$doc.kind] = $doc) |
            strenv(EXPECTED) as $name |
            (.MutatingWebhookConfiguration.webhooks + .ValidatingWebhookConfiguration.webhooks) as $hooks |
            (
                (.Service.metadata.name == $name) and
                (.Deployment.spec.template.spec.containers[].args | any_c(. == ("--service-name=" + $name))) and
                (($hooks | length) == 7) and ($hooks | all_c(.clientConfig.service.name == $name)) and
                (.Certificate.spec.dnsNames | any_c(. == ($name + ".demo-ns.svc"))) and
                (.Certificate.spec.dnsNames | any_c(. == ($name + ".demo-ns.svc.cluster.local")))
            )
        ' -
}

check_webhook_service kthena-controller-manager-webhook
check_webhook_service demo-webhook --set-string workload.controllerManager.webhook.tls.serviceName=demo-webhook
# A valid Service name can also be a YAML boolean.
check_webhook_service true --set-string workload.controllerManager.webhook.tls.serviceName=true
