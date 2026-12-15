"""Require a Tide merge commit when an ODH pull request imports branch history."""

import json
import os
import re
import subprocess
import tempfile


LABEL = "tide/merge-method-merge"


def imports_source_history(repo, source_repo, head, base_sha):
    """Check for shared source commits that the target does not already have."""
    with tempfile.TemporaryDirectory() as directory:

        def git(*args):
            return subprocess.check_output(["git", "-C", directory, *args], text=True)

        git("init", "--bare", "--quiet")
        fetch = ("fetch", "--quiet", "--no-tags", "--filter=tree:0")
        git(*fetch, f"https://github.com/{repo}.git", head, base_sha)
        git(
            *fetch,
            f"https://github.com/{source_repo}.git",
            "refs/heads/master:refs/heads/sync-source",
        )
        incoming = set(git("rev-list", head, "--not", base_sha).splitlines())
        upstream = git(
            "rev-list", "refs/heads/sync-source", "--not", base_sha
        ).splitlines()
        return not incoming.isdisjoint(upstream)


def main():
    # Even on a rerun, use the current labels for the commit under review.
    repo = os.environ["GITHUB_REPOSITORY"]
    number = os.environ["PR_NUMBER"]
    pr = json.loads(
        subprocess.check_output(["gh", "api", f"repos/{repo}/pulls/{number}"])
    )
    head = pr["head"]["sha"]
    if head != os.environ["EVENT_HEAD"]:
        raise SystemExit("PR head changed; use the check on the current commit.")

    base = pr["base"]["ref"]
    if base == "master":
        source_repo = "kserve/kserve"
        source_branch = "upstream-master"
        source_title = r"(?:upstream|kserve)[ /]master"
    elif base.startswith("release-"):
        source_repo = repo
        source_branch = "master"
        source_title = r"(?:odh[ /])?master"
    else:
        print("No ODH sync route for this target.")
        return 0

    if LABEL in {entry["name"] for entry in pr["labels"]}:
        print(f"PR has {LABEL}.")
        return 0

    # Recognize sync-resolve branches, scheduled release syncs, and manual sync titles.
    target = re.escape(base)
    named_branch = re.fullmatch(
        rf"(?:sync-|auto-sync/){source_branch}-to-{target}(?:-\d{{8}})?",
        pr["head"]["ref"],
    )
    named_route = re.match(
        rf"^(?:chore(?:\(sync\))?:\s*)?sync\s+{source_title}\s+"
        rf"(?:to|into|with)\s+(?:odh[ /])?{target}(?:$|[\s:(])",
        pr["title"].strip(),
        re.I,
    )
    if (
        named_branch
        or named_route
        or imports_source_history(repo, source_repo, head, pr["base"]["sha"])
    ):
        print(
            f"::error::Add the {LABEL} label to this branch sync so Tide preserves the source commits."
        )
        return 1
    print("No sync name or new source commits found.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
