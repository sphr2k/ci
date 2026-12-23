import datetime
import io
import unittest
from unittest.mock import patch

import notify_autopilot

BASE_ENV = {
    "FORGE_ORIGIN": "https://forge.example",
    "ACTIONS_ID_TOKEN_REQUEST_URL": "https://runner.example/id?api-version=1",
    "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "fixture-runtime-token",
}


class NotifyAutopilotTest(unittest.TestCase):
    def future_expiry(self):
        return (datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(minutes=15)).isoformat()

    def make_http(self, *, fail_dispatch=False, sts_overrides=None):
        calls = []

        def fake_http(method, url, bearer, payload=None, *, headers=None, expected=(200,)):
            calls.append((method, url, bearer, payload, headers, expected))
            if method == "GET":
                return {"value": "fixture-oidc-jwt"}
            if url == "https://forge.example/v1/sts/github/token":
                response = {
                    "scope": payload["scope"],
                    "permissions": payload["permissions"],
                    "token_type": "Bearer",
                    "expires_at": self.future_expiry(),
                    "token": "ghs_fixture_token",
                }
                if sts_overrides:
                    response.update(sts_overrides)
                return response
            if url.endswith("/dispatches"):
                if fail_dispatch:
                    raise RuntimeError("dispatch failed")
                return None
            if url == "https://api.github.com/installation/token":
                return None
            raise AssertionError(f"unexpected URL {url}")

        return calls, fake_http

    def test_default_payload_masks_and_revokes_token(self):
        calls, fake_http = self.make_http()
        with patch.object(notify_autopilot, "http_call", side_effect=fake_http), \
                patch("sys.stdout", new_callable=io.StringIO) as out:
            notify_autopilot.notify(dict(BASE_ENV))

        self.assertEqual(out.getvalue().strip(), "::add-mask::ghs_fixture_token")
        self.assertEqual(len(calls), 4)
        oidc_call, sts_call, dispatch_call, revoke_call = calls
        self.assertEqual(oidc_call[:3], ("GET", "https://runner.example/id?api-version=1&audience=forge-github",
                                          "fixture-runtime-token"))
        self.assertEqual(sts_call[:4], (
            "POST",
            "https://forge.example/v1/sts/github/token",
            "fixture-oidc-jwt",
            {
                "scope": {"owner": "sphr2k", "repositories": {"selection": "selected", "names": ["cloud"]}},
                "permissions": {"repository": {"actions": "write"}},
            },
        ))
        self.assertEqual(dispatch_call[:4], (
            "POST",
            "https://api.github.com/repos/sphr2k/cloud/actions/workflows/autopilot.yml/dispatches",
            "ghs_fixture_token",
            {"ref": "main"},
        ))
        self.assertEqual(revoke_call[:4], (
            "DELETE",
            "https://api.github.com/installation/token",
            "ghs_fixture_token",
            None,
        ))

    def test_explicit_target_and_stack_input(self):
        calls, fake_http = self.make_http()
        env = dict(
            BASE_ENV,
            TARGET_REPOSITORY="acme/cd",
            TARGET_WORKFLOW="deploy.yaml",
            TARGET_REF="release",
            TARGET_STACK="mcp-prod",
        )
        with patch.object(notify_autopilot, "http_call", side_effect=fake_http), \
                patch("sys.stdout", new_callable=io.StringIO):
            notify_autopilot.notify(env)

        dispatch_call = calls[2]
        self.assertEqual(dispatch_call[:4], (
            "POST",
            "https://api.github.com/repos/acme/cd/actions/workflows/deploy.yaml/dispatches",
            "ghs_fixture_token",
            {"ref": "release", "inputs": {"stack": "mcp-prod"}},
        ))

    def test_revokes_token_even_when_dispatch_fails(self):
        calls, fake_http = self.make_http(fail_dispatch=True)
        with patch.object(notify_autopilot, "http_call", side_effect=fake_http), \
                patch("sys.stdout", new_callable=io.StringIO):
            with self.assertRaisesRegex(RuntimeError, "dispatch failed"):
                notify_autopilot.notify(dict(BASE_ENV))

        self.assertEqual(len(calls), 4)
        self.assertEqual(calls[3][:3], (
            "DELETE",
            "https://api.github.com/installation/token",
            "ghs_fixture_token",
        ))

    def test_input_and_sts_validation_fail_closed(self):
        invalid_envs = [
            {"FORGE_ORIGIN": "http://forge.example"},
            {"FORGE_ORIGIN": "https://forge.example/extra"},
            {"TARGET_REPOSITORY": "sphr2k/cloud/extra"},
            {"TARGET_REPOSITORY": "../cloud"},
            {"TARGET_WORKFLOW": "../autopilot.yml"},
            {"TARGET_WORKFLOW": "autopilot.sh"},
            {"TARGET_REF": "main..other"},
            {"TARGET_REF": "/main"},
            {"TARGET_STACK": "INVALID_STACK"},
            {"TARGET_STACK": "a" * 64},
            {"ACTIONS_ID_TOKEN_REQUEST_URL": "http://runner.example/id"},
            {"ACTIONS_ID_TOKEN_REQUEST_TOKEN": ""},
        ]
        for bad in invalid_envs:
            with self.subTest(bad=bad), patch.object(notify_autopilot, "http_call") as http:
                with self.assertRaises(ValueError):
                    notify_autopilot.notify(dict(BASE_ENV, **bad))
                http.assert_not_called()

        bad_sts = [
            {"scope": {}},
            {"token_type": "Basic"},
            {"permissions": {"repository": {"contents": "write"}}},
            {"expires_at": "2000-01-01T00:00:00+00:00"},
            {"token": "bad token\n"},
        ]
        for overrides in bad_sts:
            calls, fake_http = self.make_http(sts_overrides=overrides)
            with self.subTest(overrides=overrides), \
                    patch.object(notify_autopilot, "http_call", side_effect=fake_http):
                with self.assertRaises(ValueError):
                    notify_autopilot.notify(dict(BASE_ENV))
                self.assertEqual(len(calls), 2)
