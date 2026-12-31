# Copyright 2026 The Kubernetes Authors.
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

"""Regression tests for nested module dependency release-note generation."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("generate-module-dependency-notes.sh")
NOTES = """## Dependencies

### Added
_Nothing has changed._

### Changed
_Nothing has changed._

### Removed
_Nothing has changed._
"""


class GenerateModuleDependencyNotesTest(unittest.TestCase):
    def setUp(self):
        for command in ("bash", "git", "go", "jq", "tar"):
            if not shutil.which(command):
                self.skipTest(f"{command} is required")

        self.temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp_dir.cleanup)
        self.repo = Path(self.temp_dir.name)
        self.module_dir = self.repo / "health-probe-proxy"
        self.module_dir.mkdir()
        self.notes_file = self.repo / "notes.md"
        self.notes_file.write_text(NOTES)
        subprocess.run(["git", "init", "-q", str(self.repo)], check=True)
        proxy = self.repo / "proxy"
        self.go_env = dict(
            os.environ,
            GOENV="off",
            GOFLAGS="",
            GOMODCACHE=str(self.repo / "modcache"),
            GONOPROXY="none",
            GOPROXY=proxy.as_uri(),
            GOSUMDB="off",
            GOTOOLCHAIN="local",
            GOWORK="off",
        )
        versions = proxy / "example.com/fork/@v"
        versions.mkdir(parents=True)
        for version in ("v1.1.0", "v1.2.0"):
            (versions / f"{version}.mod").write_text("module example.com/fork\n\ngo 1.21\n")
            (versions / f"{version}.info").write_text(f'{{"Version":"{version}","Time":"2020-01-01T00:00:00Z"}}\n')

    def commit_module(self, go_mod, message, *, resolve=False):
        (self.module_dir / "go.mod").write_text(go_mod)
        if resolve:
            subprocess.run(
                ["go", "list", "-mod=mod", "-m", "all"],
                cwd=self.module_dir,
                env=self.go_env,
                stdout=subprocess.DEVNULL,
                check=True,
            )
        subprocess.run(["git", "-C", str(self.repo), "add", "health-probe-proxy"], check=True)
        subprocess.run(
            [
                "git",
                "-C",
                str(self.repo),
                "-c",
                "user.name=Fixture",
                "-c",
                "user.email=fixture@example.com",
                "commit",
                "-qm",
                message,
            ],
            check=True,
        )

    def run_helper(self, from_rev, to_rev):
        env = dict(self.go_env, GO_MOD_SOURCE_DIR=str(self.repo))
        return subprocess.run(
            [
                "bash",
                str(SCRIPT),
                str(self.notes_file),
                from_rev,
                to_rev,
            ],
            check=False,
            capture_output=True,
            text=True,
            env=env,
        )

    def test_missing_revision_fails_instead_of_reporting_removals(self):
        self.commit_module(
            "module example.com/fixture\n\ngo 1.21\n\nrequire example.com/dep v1.0.0\n",
            "valid revision",
        )

        result = self.run_helper("HEAD", "missing-revision")

        self.assertNotEqual(result.returncode, 0)
        self.assertIn("does not resolve to a commit", result.stderr)
        self.assertNotIn("### Removed", result.stdout)

    def test_version_qualified_replace_versions_are_compared(self):
        before = """module example.com/fixture

go 1.21

require example.com/dep v1.0.0

replace example.com/dep v1.0.0 => example.com/fork v1.1.0
replace example.com/dep => example.com/fork v1.9.9
"""
        self.commit_module(before, "before replacement bump", resolve=True)
        self.commit_module(
            before.replace("fork v1.1.0", "fork v1.2.0"),
            "after replacement bump",
            resolve=True,
        )

        result = self.run_helper("HEAD^", "HEAD")

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("- example.com/dep: v1.1.0 → v1.2.0", result.stdout)
        self.assertNotIn("v1.9.9", result.stdout)


if __name__ == "__main__":
    unittest.main()
