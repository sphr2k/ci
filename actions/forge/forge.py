#!/usr/bin/env python3
"""Lease the credentials that the Forge policy grants this GitHub Actions job.

Forge lists the grants, so a job never repeats its rights. With FORGE_RUN the credentials exist only for
that command, and the GitHub token is revoked afterwards. Without it they go to the later steps of the job.
"""
import base64
import contextlib
import datetime
import json
import os
import re
import secrets as random
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

# Type of a grant: path of its exchange and the variable for each returned value.
EXCHANGES = {
    "github": ("github/token", {"token": "GH_TOKEN"}),
    "doppler": ("doppler/token", {"token": "DOPPLER_TOKEN"}),
    "oracle": ("oracle/token", {"token": "OCI_RESOURCE_PRINCIPAL_RPST"}),
    "cloudflare-api": ("cloudflare/token", {"token": "CLOUDFLARE_API_TOKEN"}),
    "cloudflare-r2": ("cloudflare/r2", {"access_key_id": "AWS_ACCESS_KEY_ID", "session_token": "AWS_SESSION_TOKEN",
                                        "secret_access_key": "AWS_SECRET_ACCESS_KEY"}),
}


class Denied(Exception):
    """A failed lease. The message holds no credentials."""
    retry_after = None


def require(condition, message):
    if not condition:
        raise Denied(message)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def call(label, url, bearer, body=None, method=None, headers=None):
    message = urllib.request.Request(url, method=method, data=None if body is None else json.dumps(body).encode(),
                                     headers={"Authorization": "Bearer " + bearer, "Content-Type": "application/json",
                                              **(headers or {})})
    try:
        with urllib.request.build_opener(NoRedirect).open(message, timeout=30) as response:
            raw = response.read(1 << 20)
        return json.loads(raw) if raw else None
    except urllib.error.HTTPError as error:
        # Forge explains a refusal with a fixed code such as permission_denied.
        code = re.search(rb'"error":\s*"([a-z_]{1,64})"', error.read(4096))
        denied = Denied(f"{label}: HTTP {error.code}" + (f" {code[1].decode()}" if code else ""))
        if error.code == 429:
            seconds = error.headers.get("Retry-After", "")
            denied.retry_after = max(1, int(seconds)) if seconds.isdecimal() else 5
        raise denied from None
    except (OSError, ValueError) as error:
        raise Denied(f"{label}: {type(error).__name__}") from None


def mask(value):
    for line in value.splitlines():
        if line.strip():
            print(f"::add-mask::{line}", flush=True)
    return value


def identity(env, audience):
    """Request the job's GitHub token for one audience."""
    url = env.get("ACTIONS_ID_TOKEN_REQUEST_URL", "")
    require(url.startswith("https://") and env.get("ACTIONS_ID_TOKEN_REQUEST_TOKEN"), "the job needs id-token: write")
    return call("GitHub identity", f"{url}{'&' if '?' in url else '?'}audience={audience}",
                env["ACTIONS_ID_TOKEN_REQUEST_TOKEN"])["value"]


def forge(env, path, audience, body=None):
    origin = env.get("FORGE_ORIGIN", "")
    require(re.fullmatch(r"https://[A-Za-z0-9.-]+", origin), "invalid FORGE_ORIGIN")
    # All stacks share one caller workflow, so a stack's job has to name its stack.
    stack = env.get("FORGE_STACK")
    # Forge issues a limited number of tokens at a time. Many update pull requests at once exceed it for minutes.
    deadline = time.monotonic() + 600
    while True:
        try:
            return call("Forge " + audience, f"{origin}/v1/sts/{path}", identity(env, "forge-" + audience), body,
                        headers={"Forge-Stack": stack} if stack else None)
        except Denied as denied:
            if denied.retry_after is None or time.monotonic() + denied.retry_after > deadline:
                raise
            time.sleep(denied.retry_after)


def grants(env, types=(), r2_prefix=""):
    """List the job's grants, limited to the types and the R2 directory if given."""
    require(set(types) <= set(EXCHANGES), "unknown credential type")
    held = [grant for grant in forge(env, "grants", "grants")["grants"]
            if (not types or grant["type"] in types)
            and (not r2_prefix or grant["type"] != "cloudflare-r2" or grant["request"]["r2"]["prefix"] == r2_prefix)]
    kinds = [grant["type"] for grant in held]
    require(kinds, "Forge grants this job nothing of the requested kind")
    require(len(set(kinds)) == len(kinds), "several grants of one type, select one with types or r2-prefix")
    require(not r2_prefix or "cloudflare-r2" in kinds, "no R2 grant for " + r2_prefix)
    return held


def exchange(env, grant):
    kind, body, extra = grant["type"], grant.get("request"), {}
    if kind == "oracle":
        body, extra = oracle(env)
    path, names = EXCHANGES[kind]
    result = forge(env, path, kind, body)
    values = {name: mask(result[key]) for key, name in names.items()}
    expiry = datetime.datetime.fromisoformat(result["expires_at"].replace("Z", "+00:00"))
    require(expiry.timestamp() > time.time() + 60, f"Forge {kind}: the credentials expire too soon")
    return {**values, **extra}


def oracle(env):
    """Oracle's token works only with a key that this job creates. It verifies a second GitHub token itself."""
    def openssl(*args, stdin=None):
        return subprocess.run(["openssl", *args], input=stdin, check=True, capture_output=True, timeout=60).stdout
    key = openssl("genrsa", "2048")
    public = base64.b64encode(openssl("rsa", "-pubout", "-outform", "DER", stdin=key)).decode()
    return ({"subject_token": identity(env, "oracle"), "public_key": public},
            {"OCI_RESOURCE_PRINCIPAL_VERSION": "2.2", "OCI_RESOURCE_PRINCIPAL_PRIVATE_PEM": mask(key.decode())})


def doppler(env, grant, names):
    """Read the named secrets of the granted Doppler config. The Doppler token itself goes nowhere else."""
    token = exchange(env, grant)["DOPPLER_TOKEN"]
    query = urllib.parse.urlencode({**grant["request"], "format": "json", "secrets": ",".join(sorted(names))})
    found = call("Doppler", "https://api.doppler.com/v3/configs/config/secrets/download?" + query, token)
    missing = sorted(name for name in names if not found.get(name))
    require(not missing, "missing in Doppler: " + ", ".join(missing))
    return {name: mask(found[name]) for name in names}


def secrets(env, names):
    grant, = grants(env, ["doppler"])
    return doppler(env, grant, names)


def lease(env, types=(), r2_prefix="", names=()):
    """Exchange the job's grants for environment variables."""
    values = {}
    for grant in grants(env, types, r2_prefix):
        if grant["type"] != "doppler":
            values.update(exchange(env, grant))
        elif names:
            values.update(doppler(env, grant, names))
    return values


@contextlib.contextmanager
def leased(*args, **options):
    """Lease for one piece of work and revoke the GitHub token afterwards. The other types cannot be revoked."""
    values = lease(*args, **options)
    try:
        yield values
    finally:
        if "GH_TOKEN" in values:
            try:
                call("revocation", "https://api.github.com/installation/token", values["GH_TOKEN"], method="DELETE")
            except Denied as error:
                print(f"::warning::The GitHub token stays valid until it expires ({error})")


def export(values):
    """Pass variables to the later steps of the job."""
    with open(os.environ["GITHUB_ENV"], "a", encoding="utf-8") as file:
        for name, value in values.items():
            end = "EOF_" + random.token_hex(16)
            file.write(f"{name}<<{end}\n{value}\n{end}\n")


def main(env):
    wanted = (env, env.get("FORGE_TYPES", "").split(), env.get("FORGE_R2_PREFIX", ""), env.get("FORGE_SECRETS", "").split())
    if not env.get("FORGE_RUN"):
        export(lease(*wanted))
        return 0
    with leased(*wanted) as values:
        return subprocess.run(["bash", "-eo", "pipefail", "-c", env["FORGE_RUN"]], env={**env, **values}).returncode


if __name__ == "__main__":
    try:
        sys.exit(main(dict(os.environ)))
    except Denied as error:
        sys.exit(f"::error::{error}")
