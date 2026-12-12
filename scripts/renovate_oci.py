"""One scheduled Renovate invocation. No caller checkout, hooks, or static tokens."""
import datetime
import json
import os
import re
import subprocess
import sys
import time
import urllib.parse
import urllib.request


IMAGE = "docker.io/renovate/renovate:45.30.8@sha256:5ea181fef9eb30319f5f563632a3b51c8c82d255807cad497fd6d1bcedbc72c1"
PERMISSIONS = {"contents": "write", "pull_requests": "write", "issues": "read"}
TIMEOUT = 15 * 60


def check(ok):
    if not ok:
        raise ValueError("invalid discovery context or exchange")


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def request(url, bearer, payload=None):
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(url, data=data, headers={
        "Authorization": "Bearer " + bearer, "Content-Type": "application/json"})
    with urllib.request.build_opener(NoRedirect).open(req, timeout=20) as response:
        check(response.status == 200)
        return json.loads(response.read(65536))


def installation(env, repo):
    origin = env["FORGE_ORIGIN"]
    check(re.fullmatch(r"https://[a-zA-Z0-9.-]+", origin))
    url = env["ACTIONS_ID_TOKEN_REQUEST_URL"]
    check(urllib.parse.urlsplit(url).scheme == "https")
    url += ("&" if "?" in url else "?") + "audience=forge-github"
    identity = request(url, env["ACTIONS_ID_TOKEN_REQUEST_TOKEN"])["value"]
    owner, name = repo.split("/")
    scope = {"owner": owner, "repositories": {"selection": "selected", "names": [name]}}
    response = request(origin + "/v1/sts/github/token", identity, {
        "scope": scope, "permissions": {"repository": PERMISSIONS}})
    check(response["scope"] == scope and response["token_type"] == "Bearer")
    privileges = response["permissions"]
    check(set(privileges) == {"repository"} and
          privileges["repository"] in (PERMISSIONS, {**PERMISSIONS, "metadata": "read"}))
    expiry = datetime.datetime.fromisoformat(response["expires_at"].replace("Z", "+00:00"))
    check(expiry.tzinfo and TIMEOUT + 60 < expiry.timestamp() - time.time() <= 3600)
    check(re.fullmatch(r"ghs_[A-Za-z0-9_.-]+", response["token"]))
    return response["token"]


def config(repo, reader, dry_run):
    # Only the GHCR main pin format is enabled in the privileged writer.
    return {
        "platform": "github", "repositories": [repo], "autodiscover": False, "exitCodeForErrors": True,
        "onboarding": False, "requireConfig": "ignored", "inheritConfig": False,
        "automerge": False, "dependencyDashboard": {"enabled": False}, "fetchChangeLogs": "off",
        "allowPlugins": False, "allowScripts": False, "allowedCommands": [],
        "useCloudMetadataServices": False, "internalHostAccess": "block",
        "enabledManagers": ["custom.regex"], "additionalBranchPrefix": "{{parentDir}}/",
        "hostRules": [{"hostType": "docker", "matchHost": "https://ghcr.io/",
                       "username": "x-access-token", "password": reader,
                       "abortOnError": True}],
        "customManagers": [{
            "customType": "regex",
            "managerFilePatterns": [r"/^stacks\/[a-z0-9][a-z0-9-]*\/release-pin\.json$/"],
            "matchStrings": [r'"artifact": "(?<depName>ghcr\.io/[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9._/-]*):(?<currentValue>main)@(?<currentDigest>sha256:[a-f0-9]{64})"'],
            "datasourceTemplate": "docker", "versioningTemplate": "exact",
            "autoReplaceStringTemplate": '"artifact": "{{{depName}}}:main@{{{newDigest}}}"',
        }],
        "packageRules": [{"matchManagers": ["custom.regex"], "allowedVersions": "/^main$/"}],
        **({"dryRun": "full"} if dry_run else {}),
    }


def discover(env):
    repo = env["GITHUB_REPOSITORY"]
    check(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9-]*/[a-zA-Z0-9][a-zA-Z0-9_.-]*", repo)
          and env["GITHUB_EVENT_NAME"] == "schedule" and env["GITHUB_REF"] == "refs/heads/main"
          and env["RUNNER_ENVIRONMENT"] == "github-hosted" and env["DRY_RUN"] in ("true", "false")
          and env["REGISTRY_READER"])
    isolated = {"PATH": env["PATH"], "HOME": env["HOME"]}
    subprocess.run(["docker", "pull", IMAGE], env=isolated.copy(), check=True, timeout=150)
    writer = installation(env, repo)
    check(writer != env["REGISTRY_READER"])
    isolated.update(RENOVATE_TOKEN=writer, RENOVATE_CONFIG=json.dumps(
        config(repo, env["REGISTRY_READER"], env["DRY_RUN"] == "true")))
    # Ephemeral filesystem, no host mounts, fresh cache and no inherited OIDC context.
    subprocess.run(["docker", "run", "--rm", "--pull=never", "--cap-drop=ALL",
                    "--security-opt=no-new-privileges", "-e", "RENOVATE_TOKEN",
                    "-e", "RENOVATE_CONFIG", IMAGE], env=isolated, timeout=TIMEOUT,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)


if __name__ == "__main__":
    try:
        discover(os.environ)
    except Exception:
        sys.exit("scheduled discovery failed, no credentials or provider output logged")
