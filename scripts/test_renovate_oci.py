import datetime
import json
import re
import subprocess
import unittest
from unittest.mock import patch

import renovate_oci as job

ENV = dict(GITHUB_REPOSITORY="example/project", GITHUB_REF="refs/heads/main",
           GITHUB_EVENT_NAME="schedule", RUNNER_ENVIRONMENT="github-hosted",
           DRY_RUN="true", FORGE_ORIGIN="https://issuer.example",
           REGISTRY_READER="fixture-reader", ACTIONS_ID_TOKEN_REQUEST_TOKEN="fixture-runtime",
           ACTIONS_ID_TOKEN_REQUEST_URL="https://runner.example/id?api-version=1",
           HOME="/tmp", PATH="/usr/bin")


class ScheduledDiscovery(unittest.TestCase):
    def exchange(self, **overrides):
        def fake(url, bearer, payload=None):
            if payload is None:
                self.assertEqual(url, ENV["ACTIONS_ID_TOKEN_REQUEST_URL"] + "&audience=forge-github")
                self.assertEqual(bearer, "fixture-runtime")
                return {"value": "fixture-jwt"}
            self.assertEqual(url, "https://issuer.example/v1/sts/github/token")
            self.assertEqual(bearer, "fixture-jwt")
            self.assertEqual(payload["scope"], {"owner": "example", "repositories": {
                "selection": "selected", "names": ["project"]}})
            self.assertEqual(payload["permissions"], {"repository": {
                "contents": "write", "pull_requests": "write", "issues": "read"}})
            expiry = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(minutes=59)
            return {**payload, "token_type": "Bearer", "token": "ghs_fixture",
                    "expires_at": expiry.isoformat(), **overrides}
        return fake

    def test_isolation(self):
        for dry in ("true", "false"):
            with patch.object(job, "request", self.exchange()), patch.object(subprocess, "run") as run:
                job.discover(dict(ENV, DRY_RUN=dry, RENOVATE_CONFIG="bad", GH_TOKEN="bad"))
                pull, execute = run.call_args_list
                self.assertEqual(set(pull.kwargs["env"]), {"PATH", "HOME"})
                self.assertEqual(execute.args[0][-1], job.IMAGE)
                self.assertNotIn("ghs_fixture", str(execute.args))
                self.assertNotIn("fixture-reader", str(execute.args))
                settings = execute.kwargs["env"]
                self.assertEqual(settings["RENOVATE_TOKEN"], "ghs_fixture")
                self.assertNotIn("fixture-jwt", str(settings))
                self.assertNotIn("fixture-runtime", str(settings))
                cfg = json.loads(settings["RENOVATE_CONFIG"])
                self.assertEqual(cfg["repositories"], ["example/project"])
                self.assertEqual(cfg.get("dryRun"), "full" if dry == "true" else None)
                self.assertEqual(cfg["requireConfig"], "ignored")
                self.assertTrue(cfg["exitCodeForErrors"])
                self.assertFalse(cfg["automerge"] or cfg["allowScripts"] or cfg["allowedCommands"])
                rule, = cfg["hostRules"]
                self.assertEqual(rule["password"], "fixture-reader")
                self.assertEqual(rule["matchHost"], "https://ghcr.io/")
                self.assertTrue(rule["abortOnError"])
                pattern = cfg["customManagers"][0]["matchStrings"][0].replace("(?<", "(?P<")
                pin = '"artifact": "ghcr.io/example/project:main@sha256:' + 'a'*64 + '"'
                self.assertTrue(re.fullmatch(pattern, pin))
                self.assertFalse(re.fullmatch(pattern, pin.replace("ghcr.io", "ghcr.io.invalid")))

    def test_refused(self):
        for bad in (dict(GITHUB_REF="refs/heads/side"), dict(GITHUB_EVENT_NAME="push"),
                    dict(RUNNER_ENVIRONMENT="self-hosted"), dict(REGISTRY_READER=""),
                    dict(GITHUB_REPOSITORY="example/repo,example/other"), dict(DRY_RUN="no")):
            with patch.object(job, "request") as http, patch.object(subprocess, "run") as run:
                with self.assertRaises(ValueError):
                    job.discover(dict(ENV, **bad))
                http.assert_not_called()
                run.assert_not_called()
        for bad in (dict(scope={}), dict(permissions={"repository": {"actions": "write"}}),
                    dict(token_type="Basic"), dict(token=""), dict(expires_at="2000-01-01T00:00:00Z")):
            with patch.object(job, "request", self.exchange(**bad)), patch.object(subprocess, "run") as run:
                with self.assertRaises(ValueError):
                    job.discover(ENV)
                run.assert_called_once()

    def test_no_retry_after_failure(self):
        with patch.object(job, "request", self.exchange()), patch.object(
                subprocess, "run", side_effect=[None, subprocess.CalledProcessError(1, ["docker"])]) as run:
            with self.assertRaises(subprocess.CalledProcessError):
                job.discover(ENV)
            self.assertEqual(run.call_count, 2)
