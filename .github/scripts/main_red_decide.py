#!/usr/bin/env python3
"""Decide which main diagnostics lanes need an alert and converge issues."""

import argparse
from collections.abc import Iterable
import json
from pathlib import Path
import sys


RED_RESULTS = frozenset({"failure", "cancelled", "timed_out"})


def decide(lane_results: dict[str, str], newer_run_exists: bool) -> str:
    results = set(lane_results.values())
    if not results & RED_RESULTS:
        return "green"
    if results & {"failure", "timed_out"}:
        return "alert"
    return "skip-superseded" if newer_run_exists else "alert"


def lanes_to_alert(
    lane_results: dict[str, str], newer_run_exists: bool
) -> list[tuple[str, str]]:
    if decide(lane_results, newer_run_exists) != "alert":
        return []
    return sorted(
        (lane, result)
        for lane, result in lane_results.items()
        if result in {"failure", "timed_out"}
        or (result == "cancelled" and not newer_run_exists)
    )


def converge(open_issue_numbers: Iterable[int]) -> tuple[int | None, list[int]]:
    numbers = sorted(set(open_issue_numbers))
    return (numbers[0], numbers[1:]) if numbers else (None, [])


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--needs-json", type=Path)
    parser.add_argument("--newer-run-exists", choices=("true", "false"))
    parser.add_argument("--lanes", action="store_true")
    parser.add_argument("--converge", action="store_true")
    args = parser.parse_args(argv)

    if args.converge:
        if args.needs_json is not None or args.newer_run_exists is not None or args.lanes:
            parser.error("--converge cannot be combined with decision arguments")
    elif args.needs_json is None or args.newer_run_exists is None:
        parser.error("--needs-json and --newer-run-exists are required")

    try:
        if args.converge:
            issues = json.load(sys.stdin)
            if not isinstance(issues, list):
                raise ValueError("issue input must be a JSON array")
            numbers = []
            for issue in issues:
                number = issue.get("number") if isinstance(issue, dict) else issue
                if type(number) is not int:
                    raise ValueError("each issue must have an integer number")
                numbers.append(number)
            keeper, to_close = converge(numbers)
            print(f"keeper {keeper if keeper is not None else 'none'}")
            for number in to_close:
                print(f"close {number}")
            return 0

        needs = json.loads(args.needs_json.read_text(encoding="utf-8"))
        if not isinstance(needs, dict):
            raise ValueError("needs input must be a JSON object")
        lane_results = {}
        for lane, details in needs.items():
            if not isinstance(details, dict) or not isinstance(details.get("result"), str):
                raise ValueError(f"lane {lane!r} must have a string result")
            lane_results[lane] = details["result"]
        newer = args.newer_run_exists == "true"
        if args.lanes:
            for lane, result in lanes_to_alert(lane_results, newer):
                print(f"{lane}\t{result}")
        else:
            print(decide(lane_results, newer))
    except (OSError, UnicodeError, ValueError) as error:
        parser.error(str(error))
    return 0


if __name__ == "__main__":
    sys.exit(main())
