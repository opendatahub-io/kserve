"""Exercise the Actions policy against local Git histories without a GitHub token."""

import json
import os
from pathlib import Path
import subprocess
import sys

import pytest
import yaml


WORKFLOW = Path(__file__).parents[2] / ".github/workflows/sync-merge-label.yml"
REPO = "opendatahub-io/kserve"
LABEL = "tide/merge-method-merge"


@pytest.fixture(scope="module")
def history(tmp_path_factory):
    root = tmp_path_factory.mktemp("history")
    git_env = dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")

    def git(*args, text=""):
        return subprocess.run(
            ["git", "-c", "user.name=Test", "-c", "user.email=t@example.org", *args],
            cwd=root,
            env=git_env,
            input=text,
            text=True,
            capture_output=True,
            check=True,
        ).stdout.strip()

    git("init", "--bare", "--initial-branch=master")
    tree = git("mktree")

    def commit(name, *parents):
        return git(
            "commit-tree",
            tree,
            *(word for p in parents for word in ("-p", p)),
            "-m",
            name,
        )

    common = commit("shared")
    odh = commit("ODH only", common)
    upstream = commit("upstream only", common)
    merged = commit("merge", odh, upstream)
    topic = commit("docs", odh)
    git("update-ref", "refs/heads/master", odh)
    git("update-ref", "refs/heads/proposal", merged)
    git("update-ref", "refs/heads/topic", topic)
    upstream_repo = root / "upstream.git"
    git("clone", "--bare", str(root), str(upstream_repo))
    git("-C", str(upstream_repo), "update-ref", "refs/heads/master", upstream)
    stub = root / "gh"
    stub.write_text('#!/bin/sh\nprintf "%s\\n" "$PR_METADATA"\n')
    stub.chmod(0o755)
    env = dict(
        git_env,
        PATH=f"{root}:{os.environ['PATH']}",
        GIT_ALLOW_PROTOCOL="file",
        GIT_CONFIG_COUNT="2",
        GITHUB_REPOSITORY=REPO,
        PR_NUMBER="123",
        GIT_CONFIG_KEY_0=f"url.{root.as_uri()}.insteadOf",
        GIT_CONFIG_VALUE_0=f"https://github.com/{REPO}.git",
        GIT_CONFIG_KEY_1=f"url.{upstream_repo.as_uri()}.insteadOf",
        GIT_CONFIG_VALUE_1="https://github.com/kserve/kserve.git",
    )
    return dict(
        common=common, odh=odh, upstream=upstream, merged=merged, topic=topic
    ), env


@pytest.mark.parametrize(
    "base,base_sha,head,title,branch,labels,stale,expected",
    [
        ("master", "odh", "merged", "Update", "topic", [], False, "::error::"),
        ("master", "odh", "merged", "Update", "topic", [LABEL], False, "PR has"),
        (
            "master",
            "odh",
            "merged",
            "Update",
            "topic",
            [LABEL],
            True,
            "PR head changed",
        ),
        ("master", "merged", "merged", "Update", "topic", [], False, "No sync"),
        ("release-v0.17", "common", "odh", "Update", "topic", [], False, "::error::"),
        (
            "master",
            "odh",
            "topic",
            "docs(sync): update policy",
            "auto-sync/docs",
            [],
            False,
            "No sync",
        ),
        (
            "master",
            "odh",
            "topic",
            "chore: sync upstream/master to master",
            "topic",
            [],
            False,
            "::error::",
        ),
        (
            "release-v0.17",
            "odh",
            "topic",
            "Update",
            "auto-sync/master-to-release-v0.17",
            [],
            False,
            "::error::",
        ),
    ],
)
def test_sync_policy(
    history, base, base_sha, head, title, branch, labels, stale, expected
):
    commits, env = history
    pr = {
        "base": {"ref": base, "sha": commits[base_sha]},
        "head": {"ref": branch, "sha": commits[head]},
        "title": title,
        "labels": [{"name": name} for name in labels],
    }
    policy = yaml.safe_load(WORKFLOW.read_text())["jobs"]["sync-merge-label"]["steps"][
        0
    ]["run"]
    result = subprocess.run(
        [sys.executable, "-c", policy],
        text=True,
        capture_output=True,
        env=dict(
            env,
            PR_METADATA=json.dumps(pr),
            EVENT_HEAD=commits["common" if stale else head],
        ),
    )
    assert expected in result.stdout + result.stderr
    assert result.returncode == int(stale or expected == "::error::")
