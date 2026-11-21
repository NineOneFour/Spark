#!/usr/bin/env python3
"""Run the Spark skill in every project whose snapshot is older than its code.

The script lives at the top of SparkRoot, next to spark_client.py, and asks the
local Spark what to do (GET /api/autospark): the scan roots, the every_git_repo
setting, and the folders already linked to a snapshot.

One walk over the scan roots notes git repos and old spark.md files.

Adoption: a folder with an old spark.md and no link has that file sent to Spark
once, as it is, keeping whichever snapshot is newer. Claude is not run for it.

Folders checked: linked folders, adopted folders, and, when every_git_repo is
on, git repos with no linked or adopted folder at or under them. A folder is
stale when Spark has no snapshot for it, or its newest commit, not counting
commits that touch only spark.md, is newer than the snapshot's last_updated.
For each stale folder it runs `claude -p "Spark, go"` there, unattended; the
skill sends the snapshot to Spark itself and writes no file.

Usage: autospark.py [CLAUDE], where CLAUDE is the claude binary (default: the
one on PATH). It runs once and exits; setup.sh schedules it nightly.

Python 3 standard library only.
"""

import fcntl
import logging
import os
import shutil
import subprocess
import sys
from datetime import datetime
from pathlib import Path

import spark_client

SPARK_ROOT = spark_client.SPARK_ROOT
LOCK_FILE = SPARK_ROOT / ".autospark.lock"
SPARK_FILE = "spark.md"

# Never descended into while scanning, along with any dot-directory.
SKIP_DIRS = {"node_modules", "vendor", "build", "dist"}

# One project's run; a stuck run must not hold up the rest of the night.
RUN_TIMEOUT = 20 * 60


def sh_quote(text):
    """Single-quote text for a shell, always, so the command reads the same every time."""
    return "'" + text.replace("'", "'\"'\"'") + "'"


CLIENT = sh_quote(str(SPARK_ROOT / "spark_client.py"))
TYPES_COMMAND = f"python3 {CLIENT} types"
POST_COMMAND = f"python3 {CLIENT} post"

PROMPT = f"""Spark, go.

This is an unattended run started by autospark.py: nobody can answer
questions. Wherever the skill says to ask the user, make your best guess
instead; for project_type, pick the closest name printed by:
{TYPES_COMMAND}

Send the finished snapshot to Spark with exactly this command, giving the
snapshot on standard input:
{POST_COMMAND}

Use exactly these commands; do not look for SparkRoot another way. Write no
files at all, not even spark.md."""

# Read anything, run only read-only commands and the two Spark commands; no
# file can be written.
ALLOWED_TOOLS = [
    "Skill(spark)",
    "Read",
    "Glob",
    "Grep",
    "Bash(git log:*)",
    "Bash(git status:*)",
    "Bash(git diff:*)",
    "Bash(ls:*)",
    "Bash(date:*)",
    "Bash(realpath:*)",
    f"Bash({TYPES_COMMAND})",
    f"Bash({POST_COMMAND}:*)",
]

log = logging.getLogger("autospark")


def walk(roots):
    """Return (repos, old_snapshots): the folders of every git repo and every spark.md, sorted.

    A folder is not descended into once spark.md is found there. A repo is
    descended into, since spark.md files may sit below it, but nested repos are
    not noted. A root that cannot be read is logged and skipped.
    """
    repos, snapshots = [], []
    for root in roots:
        if not root.is_dir():
            log.warning("scan %s: not a readable directory", root)
            continue
        current = None  # the repo whose subtree the walk is in
        for dirpath, dirnames, filenames in os.walk(
            root, onerror=lambda e: log.warning("scan %s: %s", e.filename, e.strerror)
        ):
            here = Path(dirpath)
            if current is not None and current != here and current not in here.parents:
                current = None
            if current is None and (".git" in dirnames or ".git" in filenames):
                repos.append(here)
                current = here
            if SPARK_FILE in filenames and (here / SPARK_FILE).is_file():
                snapshots.append(here)
                dirnames.clear()
                continue
            dirnames[:] = [d for d in dirnames if not d.startswith(".") and d not in SKIP_DIRS]
    return sorted(set(repos)), sorted(set(snapshots))


def folders_to_check(linked, adopted, repos, all_repos):
    """Return the folders to check: linked and adopted ones, plus repos without one.

    A repo that already has a linked or adopted folder at or under it is left
    as it is, so a snapshot at its top doesn't hide the ones below.
    """
    folders = set(linked) | set(adopted)
    if all_repos:
        known = set(folders)
        for repo in repos:
            if not any(f == repo or repo in f.parents for f in known):
                folders.add(repo)
    return sorted(folders)


def last_commit(folder):
    """Return the time of the newest commit under folder that touches more than spark.md.

    None when there is none, or folder is not in a git repo.
    """
    result = subprocess.run(
        ["git", "-C", str(folder), "log", "-1", "--format=%ct", "--", ".", f":(exclude){SPARK_FILE}"],
        capture_output=True, text=True,
    )
    if result.returncode != 0 or not result.stdout.strip():
        return None
    return int(result.stdout.strip())


def timestamp(value):
    """Return a last_updated string as a timestamp, or None if it has none we can read."""
    try:
        return datetime.fromisoformat(value).timestamp()
    except (TypeError, ValueError):
        return None


def stored_times():
    """Return {folder path: last_updated string} for every linked folder."""
    return {e["path"]: e.get("last_updated") or "" for e in spark_client.get_autospark()["linked"]}


def adopt(folders, linked):
    """Send each unlinked folder's old spark.md to Spark; return the folders Spark took.

    Spark records the path and keeps whichever snapshot has the newer
    last_updated. A file Spark rejects is logged and left alone. Any other
    failure (Spark down, key rejected) stops the run: raises SparkError.
    """
    adopted = []
    for folder in folders:
        if str(folder) in linked:
            continue
        try:
            content = (folder / SPARK_FILE).read_text(encoding="utf-8")
            result = spark_client.post_snapshot(content, str(folder), keep_newer=True)
        except (OSError, UnicodeDecodeError) as e:
            log.warning("%s: cannot read %s: %s", folder, SPARK_FILE, e)
            continue
        except spark_client.SparkError as e:
            if e.kind != "rejected":
                raise
            log.warning("%s: not adopted, %s", folder, e)
            continue
        log.info("%s: adopted %s as %s%s", folder, SPARK_FILE, result.get("id"),
                 "" if result.get("stored") else " (Spark already had a newer snapshot)")
        adopted.append(folder)
    return adopted


def run_skill(claude, folder, before):
    """Run the skill in folder; return True if Spark's last_updated for it changed."""
    try:
        result = subprocess.run(
            [claude, "-p", PROMPT, "--allowedTools", *ALLOWED_TOOLS, "--no-session-persistence"],
            cwd=folder, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=RUN_TIMEOUT,
        )
    except subprocess.TimeoutExpired:
        log.error("%s: claude did not finish in %d minutes", folder, RUN_TIMEOUT // 60)
        return False
    try:
        after = stored_times().get(str(folder))
    except spark_client.SparkError as e:
        log.error("%s: cannot check what Spark stored: %s", folder, e)
        return False
    if result.returncode != 0 or not after or after == before:
        output = (result.stdout + result.stderr).strip()
        log.error("%s: no new snapshot in Spark (claude exited %d): %s", folder, result.returncode, output[-2000:])
        return False
    return True


def main():
    logging.basicConfig(format="%(asctime)s %(levelname)s %(message)s", level=logging.INFO)

    claude = sys.argv[1] if len(sys.argv) > 1 else shutil.which("claude")
    if not claude:
        log.error("claude not found; pass its path as the first argument")
        return 1

    # Two runs at once would run the skill twice in the same project.
    lock = open(LOCK_FILE, "w")
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        log.info("another run is still going; nothing to do")
        return 0

    try:
        info = spark_client.get_autospark()
        roots = []
        for r in info["scan_roots"]:
            if r.strip():
                roots.append(Path(r.strip()).expanduser().resolve())
        repos, old_snapshots = walk(roots)
        log.info("found %d git repo(s) and %d spark.md file(s) under %s",
                 len(repos), len(old_snapshots), ", ".join(map(str, roots)) or "no scan roots")

        linked = {e["path"]: e.get("last_updated") or "" for e in info["linked"]}
        adopted = adopt(old_snapshots, linked)
        if adopted:
            linked = stored_times()
    except spark_client.SparkError as e:
        log.error("%s", e)
        return 1

    failed = False
    for folder in folders_to_check([Path(p) for p in linked], adopted, repos, info["every_git_repo"]):
        if not folder.is_dir():
            log.warning("%s: folder is gone", folder)
            continue
        committed = last_commit(folder)
        if committed is None:
            continue
        before = linked.get(str(folder), "")
        snapshot = timestamp(before)
        if snapshot is not None and committed <= snapshot:
            continue
        log.info("%s: %s, running the skill", folder, "no readable snapshot" if snapshot is None else "newer commits")
        if run_skill(claude, folder, before):
            log.info("%s: sent a new snapshot", folder)
        else:
            failed = True

    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
