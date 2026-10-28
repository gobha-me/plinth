#!/usr/bin/env python3
"""Check whether a newer push run of the current workflow exists on main."""

import argparse
from datetime import datetime
import json
import os
import subprocess
import sys


def newer_run_exists(current: dict, runs: list[dict]) -> bool:
    created_at = datetime.fromisoformat(current["created_at"].replace("Z", "+00:00"))
    return any(
        run["id"] != current["id"]
        and run["workflow_id"] == current["workflow_id"]
        and run["event"] == "push"
        and run["head_branch"] == "main"
        and (
            run["run_number"] > current["run_number"]
            or datetime.fromisoformat(run["created_at"].replace("Z", "+00:00"))
            > created_at
        )
        for run in runs
    )


def fetch_json(path: str) -> object:
    response = subprocess.run(
        ["gh", "api", path], check=True, capture_output=True, text=True
    )
    return json.loads(response.stdout)


def main(argv=None) -> int:
    argparse.ArgumentParser(description=__doc__).parse_args(argv)
    repo = os.environ["GH_REPO"]
    run_id = os.environ["RUN_ID"]
    current = fetch_json(f"repos/{repo}/actions/runs/{run_id}")
    workflow_id = current["workflow_id"]
    response = fetch_json(
        f"repos/{repo}/actions/workflows/{workflow_id}/runs"
        "?branch=main&event=push&per_page=50"
    )
    print("true" if newer_run_exists(current, response["workflow_runs"]) else "false")
    return 0


if __name__ == "__main__":
    sys.exit(main())
