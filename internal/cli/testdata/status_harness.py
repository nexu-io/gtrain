"""Compare a reference status reader against a state directory with every
write path disabled, for TestStatusMatchesPython.

usage: python3 -I status_harness.py <reference reader> <repo> <state dir> [--json]
"""
import argparse
import importlib.machinery
import importlib.util
import os
import sys
from pathlib import Path

script, repo, state_dir = sys.argv[1:4]
loader = importlib.machinery.SourceFileLoader("train_py", script)
m = importlib.util.module_from_spec(importlib.util.spec_from_loader("train_py", loader))
loader.exec_module(m)


def refuse(*_args, **_kwargs):
    raise RuntimeError("write attempted")


m.RepoContext.save_state = refuse
m.RepoContext.locked_state = refuse
m.RepoContext.ensure_dirs = refuse
m.RepoContext.ephemeral_worktree = refuse
read_git = m.run_git
READ_ONLY = {"rev-parse", "rev-list", "merge-base", "worktree", "diff"}


def guarded_git(cwd, *args, **kwargs):
    if args[0] not in READ_ONLY or (args[0] == "worktree" and args[1] != "list"):
        raise RuntimeError(f"unexpected git {args}")
    return read_git(cwd, *args, **kwargs)


m.run_git = guarded_git
os.environ["PATH"] = m.build_tool_path(os.environ.get("PATH"))
ctx = m.RepoContext(repo)
d = Path(state_dir)
ctx.state_dir, ctx.logs_dir, ctx.reviews_dir = d, d / "logs", d / "reviews"
ctx.state_file, ctx.config_file, ctx.lock_file = d / "state.json", d / "config.json", d / "state.lock"
ctx.caller = m.caller_label(argparse.Namespace(as_label=None))
sys.exit(m.cmd_status(ctx, argparse.Namespace(json="--json" in sys.argv[4:])))
