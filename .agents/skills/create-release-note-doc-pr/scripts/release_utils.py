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

"""Helpers shared by create_release_note_doc_pr.py and the release skill's release.py."""

from __future__ import annotations

import os
import re
import shlex
import shutil
import subprocess
import tempfile
from pathlib import Path


class CommandError(RuntimeError):
    pass


def quote_cmd(cmd: list[str]) -> str:
    return " ".join(shlex.quote(part) for part in cmd)


def print_cmd(cmd: list[str]) -> None:
    print(f"+ {quote_cmd(cmd)}")


def run(
    cmd: list[str],
    *,
    cwd: Path,
    env: dict[str, str] | None = None,
    dry_run: bool = False,
    capture: bool = False,
) -> str:
    if dry_run:
        print_cmd(cmd)
        return ""

    proc = subprocess.run(cmd, cwd=cwd, env=env, text=True, capture_output=capture)
    if proc.returncode != 0:
        stderr = (proc.stderr or "").strip()
        stdout = (proc.stdout or "").strip()
        details = stderr or stdout or f"command exited {proc.returncode}"
        raise CommandError(f"{quote_cmd(cmd)}: {details}")
    return (proc.stdout or "").rstrip("\n")


def ensure_command(name: str) -> None:
    if not shutil.which(name):
        raise CommandError(f"{name} is required but was not found in PATH.")


def resolve_bash() -> str:
    # Use the full path: on Windows, a bare "bash" can start WSL's bash even when
    # Git Bash comes first in PATH.
    bash = shutil.which("bash")
    if bash is None:
        raise CommandError("bash is required but was not found in PATH. On Windows, add Git Bash to PATH.")
    # The script writes to a temp path from this Python, so bash must be able to open it.
    probe = subprocess.run(
        [bash, "-c", 'command -v go && [ -d "$1" ]', "_", tempfile.gettempdir()],
        capture_output=True,
    )
    if probe.returncode != 0:
        raise CommandError(
            f"{bash} cannot find go or open this Python's temp directory. Use Python, bash and go from "
            "the same environment. On Windows, put Git Bash before WSL's bash in PATH, or run everything in WSL."
        )
    return bash


def release_note_env(github_env: dict[str, str]) -> dict[str, str]:
    # release-notes pulls in its own temporary clone. On Windows, Git reports the
    # executable files there as modified unless file modes are ignored.
    env = github_env.copy()
    index = int(env.get("GIT_CONFIG_COUNT") or 0)
    env["GIT_CONFIG_COUNT"] = str(index + 1)
    env[f"GIT_CONFIG_KEY_{index}"] = "core.filemode"
    env[f"GIT_CONFIG_VALUE_{index}"] = "false"
    return env


def load_github_env(repo_root: Path) -> dict[str, str]:
    env = os.environ.copy()
    if env.get("GITHUB_TOKEN"):
        return env
    if env.get("GH_TOKEN"):
        env["GITHUB_TOKEN"] = env["GH_TOKEN"]
        return env

    token = subprocess.run(
        ["gh", "auth", "token"],
        cwd=repo_root,
        text=True,
        capture_output=True,
    )
    if token.returncode == 0 and token.stdout.strip():
        env["GITHUB_TOKEN"] = token.stdout.strip()
        return env

    raise CommandError("Could not resolve GitHub token. Provide GITHUB_TOKEN, GH_TOKEN, or run 'gh auth login'.")


def parse_remote_owner_repo(
    repo_root: Path, remote: str, *, hint: str = "Provide explicit override flags."
) -> str:
    remote_url = run(["git", "-C", str(repo_root), "remote", "get-url", remote], cwd=repo_root, capture=True)
    normalized = remote_url.removesuffix(".git")
    patterns = (
        r"^git@[^:]+:([^/]+)/([^/]+)$",
        r"^https?://[^/]+/([^/]+)/([^/]+)$",
        r"^ssh://git@[^/]+/([^/]+)/([^/]+)$",
    )
    for pattern in patterns:
        match = re.match(pattern, normalized)
        if match:
            return f"{match.group(1)}/{match.group(2)}"
    raise CommandError(f"Could not derive owner/repo from remote {remote!r}. {hint}")
