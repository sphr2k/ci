#!/usr/bin/env python3
"""Dispatch a target GitHub workflow using a short-lived Forge-brokered installation token."""

import contextlib
import datetime
import json
import os
import re
import sys
import time
import urllib.parse
import urllib.request

DEFAULT_REPOSITORY = "sphr2k/cloud"
DEFAULT_WORKFLOW = "autopilot.yml"
DEFAULT_REF = "main"

ORIGIN = re.compile(r"https://[A-Za-z0-9.-]+(?::[0-9]{1,5})?")
REPOSITORY = re.compile(r"[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+")
WORKFLOW = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]*\.ya?ml|[1-9][0-9]*")
REF = re.compile(r"[A-Za-z0-9_][A-Za-z0-9_./-]*")
STACK = re.compile(r"[a-z0-9][a-z0-9-]{0,62}")
TOKEN = re.compile(r"[A-Za-z0-9_.-]+")
GITHUB_HEADERS = {"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}


def require(condition, message):
    if not condition:
        raise ValueError(message)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def http_call(method, url, bearer, payload=None, *, headers=None, expected=(200,)):
    req_headers = {"Authorization": f"Bearer {bearer}", **(headers or {})}
    data = None
    if payload is not None:
        data = json.dumps(payload).encode("utf-8")
        req_headers.setdefault("Content-Type", "application/json")
    request = urllib.request.Request(url, data=data, headers=req_headers, method=method)
    with urllib.request.build_opener(NoRedirect).open(request, timeout=20) as response:
        require(response.status in expected, f"unexpected HTTP status {response.status}")
        body = response.read(65536)
        return json.loads(body) if body else None


def validate_inputs(env):
    origin = env.get("FORGE_ORIGIN", "")
    require(isinstance(origin, str) and ORIGIN.fullmatch(origin) is not None, "invalid FORGE_ORIGIN")

    target_repo = env.get("TARGET_REPOSITORY") or DEFAULT_REPOSITORY
    require(isinstance(target_repo, str) and REPOSITORY.fullmatch(target_repo) is not None and
            all(part not in (".", "..") for part in target_repo.split("/")), "invalid TARGET_REPOSITORY")

    target_workflow = env.get("TARGET_WORKFLOW") or DEFAULT_WORKFLOW
    require(isinstance(target_workflow, str) and WORKFLOW.fullmatch(target_workflow) is not None and
            ".." not in target_workflow, "invalid TARGET_WORKFLOW")

    target_ref = env.get("TARGET_REF") or DEFAULT_REF
    require(isinstance(target_ref, str) and REF.fullmatch(target_ref) is not None and
            ".." not in target_ref and "//" not in target_ref and
            not target_ref.endswith(("/", ".")), "invalid TARGET_REF")

    target_stack = env.get("TARGET_STACK", "")
    require(isinstance(target_stack, str) and (target_stack == "" or STACK.fullmatch(target_stack) is not None),
            "invalid TARGET_STACK")

    oidc_url = env.get("ACTIONS_ID_TOKEN_REQUEST_URL", "")
    oidc_token = env.get("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
    parsed_oidc = urllib.parse.urlsplit(oidc_url)
    require(parsed_oidc.scheme == "https" and bool(parsed_oidc.netloc) and isinstance(oidc_token, str) and bool(oidc_token),
            "missing GitHub OIDC request context")

    return origin, target_repo, target_workflow, target_ref, target_stack, oidc_url, oidc_token


@contextlib.contextmanager
def installation_token(origin, oidc_url, oidc_token, repositories, requested_permissions):
    """Exchange the job identity at Forge for a masked token on exactly these repositories. Revoke it afterwards."""
    token_url = oidc_url + ("&" if "?" in oidc_url else "?") + "audience=forge-github"
    oidc_response = http_call("GET", token_url, oidc_token, expected=(200,))
    jwt = oidc_response.get("value") if isinstance(oidc_response, dict) else None
    require(isinstance(jwt, str) and bool(jwt), "missing GitHub OIDC token")

    owner, = {repository.split("/")[0] for repository in repositories}
    scope = {"owner": owner, "repositories": {
        "selection": "selected", "names": [repository.split("/")[1] for repository in repositories]}}
    sts_response = http_call(
        "POST",
        f"{origin}/v1/sts/github/token",
        jwt,
        {"scope": scope, "permissions": {"repository": requested_permissions}},
        expected=(200,),
    )
    require(isinstance(sts_response, dict) and sts_response.get("scope") == scope and
            sts_response.get("token_type") == "Bearer", "unexpected STS token response")
    privileges = sts_response.get("permissions")
    require(isinstance(privileges, dict) and set(privileges) == {"repository"} and
            privileges["repository"] in (requested_permissions, {**requested_permissions, "metadata": "read"}),
            "unexpected STS token permissions")
    expires_at = sts_response.get("expires_at")
    require(isinstance(expires_at, str) and bool(expires_at), "missing STS token expiration")
    expiry = datetime.datetime.fromisoformat(expires_at.replace("Z", "+00:00"))
    require(expiry.tzinfo is not None and expiry.timestamp() > time.time() + 10, "expired STS token")

    token = sts_response.get("token")
    require(isinstance(token, str) and TOKEN.fullmatch(token) is not None, "invalid installation token")
    print(f"::add-mask::{token}", flush=True)

    used = False
    try:
        yield token
        used = True
    finally:
        try:
            http_call("DELETE", "https://api.github.com/installation/token", token,
                      headers=GITHUB_HEADERS, expected=(204, 200))
        except Exception:
            if used:
                raise


def notify(env):
    origin, target_repo, target_workflow, target_ref, target_stack, oidc_url, oidc_token = validate_inputs(env)
    dispatch_url = f"https://api.github.com/repos/{target_repo}/actions/workflows/{target_workflow}/dispatches"
    dispatch_payload = {"ref": target_ref, **({"inputs": {"stack": target_stack}} if target_stack else {})}
    with installation_token(origin, oidc_url, oidc_token, [target_repo], {"actions": "write"}) as token:
        http_call("POST", dispatch_url, token, dispatch_payload, headers=GITHUB_HEADERS, expected=(204, 200, 201))

if __name__ == "__main__":
    try:
        notify(os.environ)
    except Exception:
        sys.exit("autopilot notification failed; no credentials logged")
