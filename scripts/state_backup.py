#!/usr/bin/env python3
"""Copy a stack's OpenTofu state to `_backup/<stack>/` in the same bucket.

`pull` reads the state with the stack's own credentials. `push` uploads the copy
with credentials that only write to the backup directory. The caller swaps them
between both calls. State content is never printed.
"""
import datetime
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request


def target(root, stack):
    """Return the endpoint and bucket that init resolved, if the state belongs to this stack."""
    backend = json.loads((Path(root) / ".terraform/terraform.tfstate").read_text())["backend"]
    config = backend["config"]
    if backend["type"] != "s3" or config["key"] != f"{stack}/terraform.tfstate":
        raise SystemExit("state backup: the backend is not this stack's directory")
    endpoint = config["endpoints"]["s3"]
    if not re.fullmatch(r"https://[a-z0-9.-]+", endpoint):
        raise SystemExit("state backup: invalid endpoint")
    return endpoint, config["bucket"]


def name(state, now):
    return f"{now:%Y%m%dT%H%M%SZ}-{int(state['serial'])}.tfstate"


def signed_put(endpoint, path, body, env, now):
    """Build an S3 PutObject request with Signature Version 4."""
    digest = hashlib.sha256(body).hexdigest()
    stamp, day = f"{now:%Y%m%dT%H%M%SZ}", f"{now:%Y%m%d}"
    headers = {"host": urllib.parse.urlsplit(endpoint).netloc, "if-none-match": "*",
               "x-amz-content-sha256": digest, "x-amz-date": stamp,
               "x-amz-security-token": env["AWS_SESSION_TOKEN"]}
    names = ";".join(sorted(headers))
    canonical = "\n".join(["PUT", path, "", *(f"{key}:{headers[key]}" for key in sorted(headers)), "", names, digest])
    scope = f"{day}/auto/s3/aws4_request"
    message = "\n".join(["AWS4-HMAC-SHA256", stamp, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    key = ("AWS4" + env["AWS_SECRET_ACCESS_KEY"]).encode()
    for part in (day, "auto", "s3", "aws4_request"):
        key = hmac.new(key, part.encode(), hashlib.sha256).digest()
    signature = hmac.new(key, message.encode(), hashlib.sha256).hexdigest()
    headers["authorization"] = (f"AWS4-HMAC-SHA256 Credential={env['AWS_ACCESS_KEY_ID']}/{scope}, "
                                f"SignedHeaders={names}, Signature={signature}")
    return urllib.request.Request(endpoint + path, data=body, headers=headers, method="PUT")


def pull(root, stack, directory):
    target(root, stack)
    raw = subprocess.run(["tofu", "state", "pull"], cwd=root, check=True, stdout=subprocess.PIPE, timeout=120).stdout
    directory.mkdir(mode=0o700)
    copy = directory / name(json.loads(raw), datetime.datetime.now(datetime.timezone.utc))
    copy.touch(mode=0o600)
    copy.write_bytes(raw)


def push(root, stack, directory, env):
    endpoint, bucket = target(root, stack)
    copy, = directory.iterdir()
    path = f"/{bucket}/_backup/{stack}/{copy.name}"
    for attempt in range(4):
        request = signed_put(endpoint, path, copy.read_bytes(), env, datetime.datetime.now(datetime.timezone.utc))
        try:
            with urllib.request.urlopen(request, timeout=60):
                break
        except urllib.error.HTTPError as error:
            # A retry after a lost response finds the object it already wrote.
            if attempt and error.code == 412:
                break
            if error.code < 500 or attempt == 3:
                raise SystemExit(f"state backup: upload failed with HTTP {error.code}") from None
        except (urllib.error.URLError, TimeoutError):
            if attempt == 3:
                raise SystemExit("state backup: upload failed") from None
        time.sleep(2 ** attempt)
    print(f"State copied to _backup/{stack}/{copy.name}")


if __name__ == "__main__":
    command, working_directory, stack_name = sys.argv[1:]
    temporary = Path(os.environ["RUNNER_TEMP"]) / "state-backup"
    if command == "pull":
        pull(working_directory, stack_name, temporary)
    elif command == "push":
        push(working_directory, stack_name, temporary, os.environ)
    else:
        sys.exit("usage: state_backup.py pull|push WORKING_DIRECTORY STACK")
