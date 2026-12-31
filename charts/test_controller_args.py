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

"""Run with python charts/test_controller_args.py (requires Helm and PyYAML)."""

import json
import subprocess
import unittest
from pathlib import Path

import yaml


class ControllerArgsTest(unittest.TestCase):
    def test_image_args_precede_generated_flags(self):
        chart = Path(__file__).resolve().parent / "kthena"
        deployment = (
            "charts/workload/templates/kthena-controller-manager/component/deployment.yaml"
        )
        for image_args in (None, [], ["--v=4", "--log-flush-frequency=10s"]):
            with self.subTest(image_args=image_args):
                command = [
                    "helm", "template", "demo", str(chart),
                    "--show-only", deployment,
                    "--set", "workload.enabled=true",
                    "--set", "workload.controllerManager.webhook.enabled=false",
                ]
                if image_args is not None:
                    command.extend([
                        "--set-json",
                        "workload.controllerManager.image.args=" + json.dumps(image_args),
                    ])
                manifest = yaml.safe_load(subprocess.check_output(command))
                container = manifest["spec"]["template"]["spec"]["containers"][0]
                args = container["args"]
                expected = ["--v=2"] if image_args is None else image_args
                self.assertEqual(args[:len(expected)], expected)
                self.assertEqual(args[len(expected)], "--enable-webhook=false")
                self.assertIn("--enable-eviction-webhook=false", args)


if __name__ == "__main__":
    unittest.main()
