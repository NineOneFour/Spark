#!/usr/bin/env python3
"""Talk to the local Spark from the host: send a snapshot, read one back, ask for types.

The script lives at the top of SparkRoot, so SparkRoot is the folder it sits
in. It reads SparkRoot/connection.json, which Spark writes:

    {"url": "http://localhost:9140", "key": "spk_..."}

The key stays inside this script: it is never printed and never put on a
command line, which keeps it out of agent transcripts.

Usage:
    spark_client.py types                     one project type per line
    spark_client.py post [--path DIR] [--keep-newer]
                                              send the snapshot on stdin; prints its id
    spark_client.py get [--path DIR]          print the stored snapshot (exit 3 if none)
    spark_client.py scan-roots                one scan root per line
    spark_client.py add-scan-root PATH        add a scan root

--path defaults to the current directory. Exit codes: 0 done, 1 error (one line
on stderr), 2 usage, 3 `get` found no snapshot.

autospark.py imports this file as a module.

Python 3 standard library only.
"""

import argparse
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

SPARK_ROOT = Path(__file__).resolve().parent
CONNECTION_FILE = SPARK_ROOT / "connection.json"

TIMEOUT = 30
# Never read more than this from a reply; Spark's own replies are small.
MAX_REPLY = 4 << 20


class SparkError(Exception):
    """A failure with a one-line message fit for stderr.

    kind is "unreachable", "key", "rejected" or "other", for callers that treat
    them differently.
    """

    def __init__(self, message, kind="other"):
        super().__init__(message)
        self.kind = kind


def connection():
    """Return (url, key) from connection.json, or raise SparkError naming the cause."""
    try:
        with open(CONNECTION_FILE, encoding="utf-8") as f:
            data = json.load(f)
    except FileNotFoundError:
        raise SparkError(f"{CONNECTION_FILE} is missing; start Spark once so it writes it") from None
    except PermissionError:
        raise SparkError(
            f"cannot read {CONNECTION_FILE}: permission denied "
            "(it is mode 0600 and owned by the user Spark runs as)"
        ) from None
    except (OSError, UnicodeDecodeError, ValueError) as e:
        raise SparkError(f"cannot read {CONNECTION_FILE}: {e}") from None
    url = data.get("url") if isinstance(data, dict) else None
    key = data.get("key") if isinstance(data, dict) else None
    if not isinstance(url, str) or not isinstance(key, str) or not url or not key:
        raise SparkError(f'{CONNECTION_FILE} must hold {{"url": ..., "key": ...}}')
    if urllib.parse.urlsplit(url).scheme not in ("http", "https"):
        raise SparkError(f"{CONNECTION_FILE}: url must start with http:// or https://")
    return url.rstrip("/"), key


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """Never follow a redirect: the key would go with it."""

    def redirect_request(self, *args, **kwargs):
        return None


# No proxies either: the key must only ever go to the URL in connection.json.
_opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect)


def _one_line(text, limit=300):
    text = re.sub(r"\s+", " ", text).strip()
    return text if len(text) <= limit else text[: limit - 1] + "…"


def _reason(body):
    """The reason in an error body: plain text, or a JSON error/reason/message field."""
    text = body.decode("utf-8", "replace")
    try:
        data = json.loads(text)
    except ValueError:
        data = None
    if isinstance(data, dict):
        for field in ("error", "reason", "message"):
            if isinstance(data.get(field), str):
                text = data[field]
                break
    return _one_line(text)


def _fail(status, body, url, what):
    reason = _reason(body)
    if status in (401, 403):
        raise SparkError(f"key rejected by Spark at {url} ({reason or 'HTTP %d' % status})", "key")
    if status == 429:
        raise SparkError(f"Spark at {url} is limiting requests ({reason or 'HTTP 429'}); try again shortly")
    if what and status == 413:
        raise SparkError(f"{what} rejected: too large ({reason or 'over the size limit'})", "rejected")
    if what and status in (400, 422):
        reason = re.sub(rf"^{what} rejected:\s*", "", reason, flags=re.I)
        raise SparkError(f"{what} rejected: {reason or 'HTTP %d' % status}", "rejected")
    raise SparkError(f"Spark at {url} answered HTTP {status}" + (f": {reason}" if reason else ""))


def request(method, path, body=None, what=None, ok_404=False):
    """Call Spark's local API; return (status, reply bytes).

    path is the route plus query, starting with /api/. A 404 returns normally
    when ok_404 is set. what names the thing being sent ("snapshot",
    "scan root") for rejection messages. Anything else that is not 2xx raises
    SparkError.
    """
    url, key = connection()
    headers = {"Authorization": f"Bearer {key}", "Accept": "application/json, text/markdown"}
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url + path, data=data, headers=headers, method=method)
    try:
        with _opener.open(req, timeout=TIMEOUT) as resp:
            return resp.status, resp.read(MAX_REPLY)
    except urllib.error.HTTPError as e:
        reply = e.read(MAX_REPLY)
        if e.code == 404 and ok_404:
            return 404, reply
        if 300 <= e.code < 400:
            raise SparkError(f"Spark at {url} redirected the request; check the url in {CONNECTION_FILE}") from None
        _fail(e.code, reply, url, what)
    except (urllib.error.URLError, OSError) as e:
        cause = getattr(e, "reason", e)
        raise SparkError(f"Spark not reachable at {url} ({cause})", "unreachable") from None


def _json(reply, route):
    try:
        data = json.loads(reply)
    except ValueError:
        raise SparkError(f"Spark's reply to {route} was not JSON") from None
    if not isinstance(data, dict):
        raise SparkError(f"Spark's reply to {route} was not a JSON object")
    return data


def get_types():
    """Return the project types Spark accepts, in its order."""
    _, reply = request("GET", "/api/types")
    types = _json(reply, "/api/types").get("types") or []
    return [t for t in types if isinstance(t, str)]


def post_snapshot(content, path, keep_newer=False):
    """Send a snapshot; return Spark's {id, stored, last_updated}."""
    _, reply = request(
        "POST", "/api/snapshots",
        {"content": content, "path": path, "keep_newer": bool(keep_newer)},
        what="snapshot",
    )
    return _json(reply, "/api/snapshots")


def get_snapshot(path):
    """Return the stored snapshot for a folder as text, or None if Spark has none."""
    status, reply = request(
        "GET", "/api/snapshots/by-path?" + urllib.parse.urlencode({"path": path}), ok_404=True
    )
    return None if status == 404 else reply.decode("utf-8")


def get_autospark():
    """Return {every_git_repo, scan_roots, linked: [{path, id, last_updated}]}."""
    _, reply = request("GET", "/api/autospark")
    info = _json(reply, "/api/autospark")
    return {
        "every_git_repo": bool(info.get("every_git_repo", True)),
        "scan_roots": [r for r in info.get("scan_roots") or [] if isinstance(r, str)],
        "linked": [e for e in info.get("linked") or [] if isinstance(e, dict) and isinstance(e.get("path"), str)],
    }


def add_scan_root(path):
    request("POST", "/api/scan-roots", {"path": path}, what="scan root")


def _folder(arg):
    return os.path.realpath(arg if arg else os.getcwd())


def _usage_error(parser, message):
    parser.error(message)  # prints usage to stderr, exits 2


def main(argv=None):
    parser = argparse.ArgumentParser(prog="spark_client.py", description="Talk to the local Spark.")
    sub = parser.add_subparsers(dest="command", required=True, metavar="COMMAND")
    sub.add_parser("types", help="print the project types, one per line")
    p = sub.add_parser("post", help="send the snapshot on stdin; print its id")
    p.add_argument("--path", help="the project folder (default: the current directory)")
    p.add_argument("--keep-newer", action="store_true", help="keep Spark's copy if it is newer")
    p = sub.add_parser("get", help="print the stored snapshot; exit 3 if there is none")
    p.add_argument("--path", help="the project folder (default: the current directory)")
    sub.add_parser("scan-roots", help="print the scan roots, one per line")
    p = sub.add_parser("add-scan-root", help="add a scan root")
    p.add_argument("root", metavar="PATH")
    args = parser.parse_args(argv)

    try:
        if args.command == "types":
            for t in get_types():
                print(t)
        elif args.command == "post":
            if sys.stdin.isatty():
                _usage_error(parser, "post reads the snapshot from standard input")
            raw = sys.stdin.buffer.read()
            if not raw.strip():
                _usage_error(parser, "post got an empty snapshot on standard input")
            try:
                content = raw.decode("utf-8")
            except UnicodeDecodeError:
                raise SparkError("snapshot rejected: not valid UTF-8") from None
            result = post_snapshot(content, _folder(args.path), args.keep_newer)
            if not isinstance(result.get("id"), str):
                raise SparkError("Spark's reply to /api/snapshots had no id")
            print(result["id"])
        elif args.command == "get":
            text = get_snapshot(_folder(args.path))
            if text is None:
                print(f"no snapshot stored for {_folder(args.path)}", file=sys.stderr)
                return 3
            sys.stdout.write(text)
        elif args.command == "scan-roots":
            for r in get_autospark()["scan_roots"]:
                print(r)
        elif args.command == "add-scan-root":
            add_scan_root(args.root)
    except SparkError as e:
        print(f"spark_client: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
