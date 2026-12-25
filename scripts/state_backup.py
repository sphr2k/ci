#!/usr/bin/env python3
"""Copy a stack's OpenTofu state to `_backup/<stack>/` in the same bucket.

`pull` reads the state with the stack's own credentials. `push` uploads the copy
with credentials that only write to the backup directory. The caller swaps them
between both calls. State content is never printed.

The copy has the bytes of the stored object, so an encrypted state stays encrypted.
`tofu state pull` would decrypt it.
"""
import datetime
import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import re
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
    return endpoint, config["bucket"], config["key"]


def name(state, now):
    return f"{now:%Y%m%dT%H%M%SZ}-{int(state['serial'])}.tfstate"


def signed(method, endpoint, path, env, now, body=None):
    """Build an S3 request with Signature Version 4. A PUT never replaces an object."""
    digest = hashlib.sha256(body or b"").hexdigest()
    stamp, day = f"{now:%Y%m%dT%H%M%SZ}", f"{now:%Y%m%d}"
    headers = {"host": urllib.parse.urlsplit(endpoint).netloc,
               "x-amz-content-sha256": digest, "x-amz-date": stamp,
               "x-amz-security-token": env["AWS_SESSION_TOKEN"]}
    if method == "PUT":
        headers["if-none-match"] = "*"
    names = ";".join(sorted(headers))
    canonical = "\n".join([method, path, "", *(f"{key}:{headers[key]}" for key in sorted(headers)), "", names, digest])
    scope = f"{day}/auto/s3/aws4_request"
    message = "\n".join(["AWS4-HMAC-SHA256", stamp, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    key = ("AWS4" + env["AWS_SECRET_ACCESS_KEY"]).encode()
    for part in (day, "auto", "s3", "aws4_request"):
        key = hmac.new(key, part.encode(), hashlib.sha256).digest()
    signature = hmac.new(key, message.encode(), hashlib.sha256).hexdigest()
    headers["authorization"] = (f"AWS4-HMAC-SHA256 Credential={env['AWS_ACCESS_KEY_ID']}/{scope}, "
                                f"SignedHeaders={names}, Signature={signature}")
    return urllib.request.Request(endpoint + path, data=body, headers=headers, method=method)


def send(what, method, endpoint, path, env, body=None):
    for attempt in range(4):
        request = signed(method, endpoint, path, env, datetime.datetime.now(datetime.timezone.utc), body)
        try:
            with urllib.request.urlopen(request, timeout=60) as response:
                return response.read()
        except urllib.error.HTTPError as error:
            # A retry after a lost response finds the object it already wrote.
            if attempt and error.code == 412:
                return None
            if error.code < 500 or attempt == 3:
                raise SystemExit(f"state backup: {what} failed with HTTP {error.code}") from None
        except (OSError, http.client.HTTPException):
            if attempt == 3:
                raise SystemExit(f"state backup: {what} failed") from None
        time.sleep(2 ** attempt)


def pull(root, stack, directory, env):
    endpoint, bucket, key = target(root, stack)
    raw = send("download", "GET", endpoint, f"/{bucket}/{key}", env)
    directory.mkdir(mode=0o700)
    copy = directory / name(json.loads(raw), datetime.datetime.now(datetime.timezone.utc))
    copy.touch(mode=0o600)
    copy.write_bytes(raw)


def push(root, stack, directory, env):
    endpoint, bucket, _ = target(root, stack)
    copy, = directory.iterdir()
    send("upload", "PUT", endpoint, f"/{bucket}/_backup/{stack}/{copy.name}", env, copy.read_bytes())
    print(f"State copied to _backup/{stack}/{copy.name}")


if __name__ == "__main__":
    command, working_directory, stack_name = sys.argv[1:]
    temporary = Path(os.environ["RUNNER_TEMP"]) / "state-backup"
    if command == "pull":
        pull(working_directory, stack_name, temporary, os.environ)
    elif command == "push":
        push(working_directory, stack_name, temporary, os.environ)
    else:
        sys.exit("usage: state_backup.py pull|push WORKING_DIRECTORY STACK")
