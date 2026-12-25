"""Run the Forge client against a fake GitHub, Forge and Doppler."""
import contextlib
import datetime
import io
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "actions/forge"))
import forge  # noqa: E402

ENV = {"FORGE_ORIGIN": "https://forge.example", "ACTIONS_ID_TOKEN_REQUEST_URL": "https://runner.example/id?v=1",
       "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "runner"}
STS = "https://forge.example/v1/sts/"


def r2(prefix):
    return {"type": "cloudflare-r2", "request": {"account": "a", "r2": {"bucket": "state", "prefix": prefix, "actions": ["GetObject"]}}}


GITHUB = {"type": "github", "request": {"scope": {"owner": "acme"}, "permissions": {"repository": {"actions": "write"}}}}
API = {"type": "cloudflare-api", "request": {"account": "a", "ttl_seconds": 1800, "api": [{"permissions": ["DNS Read"]}]}}
DOPPLER = {"type": "doppler", "request": {"project": "cloud", "config": "prd_web"}}


class ForgeTest(unittest.TestCase):
    def setUp(self):
        self.calls, self.headers, self.grants, self.lifetime = [], [], [], 900
        self.out = io.StringIO()
        self.enterContext(patch.object(forge, "call", self.call))
        self.enterContext(contextlib.redirect_stdout(self.out))

    def call(self, label, url, bearer, body=None, method=None, headers=None):
        self.calls.append((url, bearer, body))
        self.headers.append((url, headers))
        if url.startswith("https://runner.example/"):
            return {"value": "jwt:" + url.rsplit("=", 1)[1]}
        if url == STS + "grants":
            return {"grants": self.grants}
        if url.startswith("https://api.doppler.com/"):
            return {"PASS": "line1\nline2", "EMPTY": ""}
        if method == "DELETE":
            return None
        expiry = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(seconds=self.lifetime)
        names = ("access_key_id", "secret_access_key", "session_token") if url.endswith("/r2") else ("token",)
        return {"expires_at": expiry.isoformat().replace("+00:00", "Z"), **{name: "secret-" + name for name in names}}

    def test_leases_exactly_what_forge_lists_and_masks_it(self):
        self.grants = [r2("web/"), r2("_backup/web/"), DOPPLER, API]
        values = forge.lease(ENV, r2_prefix="web/", names=["PASS"])
        self.assertEqual(values, {"AWS_ACCESS_KEY_ID": "secret-access_key_id", "AWS_SECRET_ACCESS_KEY": "secret-secret_access_key",
                                  "AWS_SESSION_TOKEN": "secret-session_token", "PASS": "line1\nline2",
                                  "CLOUDFLARE_API_TOKEN": "secret-token"})
        sent = {url: (bearer, body) for url, bearer, body in self.calls if url.startswith(STS)}
        self.assertEqual(sent[STS + "grants"], ("jwt:forge-grants", None))
        self.assertEqual(sent[STS + "cloudflare/r2"], ("jwt:forge-cloudflare-r2", self.grants[0]["request"]))
        self.assertEqual(sent[STS + "cloudflare/token"], ("jwt:forge-cloudflare-api", API["request"]))
        self.assertIn("project=cloud&config=prd_web&format=json&secrets=PASS", [url for url, *_ in self.calls][-3])
        for secret in ("line1", "line2", "secret-token", "secret-session_token"):
            self.assertIn(f"::add-mask::{secret}\n", self.out.getvalue())

    def test_names_the_stack_to_forge_only(self):
        self.grants = [DOPPLER, API]
        forge.lease({**ENV, "FORGE_STACK": "web"}, names=["PASS"])
        for url, headers in self.headers:
            self.assertEqual(headers, {"Forge-Stack": "web"} if url.startswith(STS) else None)
        self.headers.clear()
        forge.lease(ENV)
        self.assertEqual({headers for _, headers in self.headers}, {None})

    def test_doppler_is_only_read_when_secrets_are_named(self):
        self.grants = [DOPPLER, API]
        self.assertEqual(set(forge.lease(ENV)), {"CLOUDFLARE_API_TOKEN"})
        with self.assertRaisesRegex(forge.Denied, "missing in Doppler: ABSENT, EMPTY"):
            forge.lease(ENV, names=["EMPTY", "ABSENT", "PASS"])

    def test_refuses_an_unclear_or_empty_selection(self):
        for held, options in (([], {}), ([API], {"types": ["github"]}), ([API], {"r2_prefix": "web/"}),
                              ([r2("a/"), r2("b/")], {}), ([API], {"types": ["unknown"]})):
            self.grants = held
            with self.subTest(options=options, held=held), self.assertRaises(forge.Denied):
                forge.lease(ENV, **options)

    def test_rejects_bad_context_and_short_lifetimes(self):
        self.grants = [API]
        for bad in ({"FORGE_ORIGIN": "http://forge.example"}, {"FORGE_ORIGIN": "https://forge.example/x"},
                    {"ACTIONS_ID_TOKEN_REQUEST_URL": "http://runner.example/id"}, {"ACTIONS_ID_TOKEN_REQUEST_TOKEN": ""}):
            with self.subTest(bad), self.assertRaises(forge.Denied):
                forge.lease({**ENV, **bad})
        self.lifetime = 30
        with self.assertRaisesRegex(forge.Denied, "expire too soon"):
            forge.lease(ENV)

    def test_oracle_token_is_bound_to_a_new_key(self):
        self.grants = [{"type": "oracle"}]
        values = forge.lease(ENV)
        body = next(body for url, _, body in self.calls if url == STS + "oracle/token")
        self.assertEqual(body["subject_token"], "jwt:oracle")
        self.assertIn("PRIVATE KEY", values["OCI_RESOURCE_PRINCIPAL_PRIVATE_PEM"])
        self.assertEqual((values["OCI_RESOURCE_PRINCIPAL_RPST"], values["OCI_RESOURCE_PRINCIPAL_VERSION"]), ("secret-token", "2.2"))

    def test_run_limits_credentials_to_the_command_and_revokes(self):
        self.grants = [GITHUB]
        env = {**os.environ, **ENV, "FORGE_RUN": 'test "$GH_TOKEN" = secret-token; false | true; exit 7'}
        self.assertEqual(forge.main(env), 1)  # pipefail
        self.assertEqual(forge.main({**env, "FORGE_RUN": 'test "$GH_TOKEN" = secret-token'}), 0)
        self.assertEqual([call for call in self.calls if call[0].startswith("https://api.github.com/")],
                         [("https://api.github.com/installation/token", "secret-token", None)] * 2)

    def test_export_keeps_the_token_for_later_steps(self):
        self.grants = [GITHUB]
        with tempfile.NamedTemporaryFile("r") as file, patch.dict(os.environ, {"GITHUB_ENV": file.name}):
            self.assertEqual(forge.main(ENV), 0)
            self.assertRegex(file.read(), r"\AGH_TOKEN<<(EOF_[0-9a-f]{32})\nsecret-token\n\1\n\Z")
        self.assertNotIn("https://api.github.com/installation/token", [url for url, *_ in self.calls])


class ErrorTest(unittest.TestCase):
    def test_names_forges_reason_without_the_response(self):
        error = forge.urllib.error.HTTPError("https://x", 403, "", {}, io.BytesIO(b'{"error":"permission_denied","x":"canary"}'))
        with patch.object(forge.urllib.request.OpenerDirector, "open", side_effect=error), \
                self.assertRaises(forge.Denied) as raised:
            forge.call("Forge github", "https://x", "canary", {})
        self.assertEqual(str(raised.exception), "Forge github: HTTP 403 permission_denied")
        self.assertIsNone(raised.exception.retry_after)

    def test_waits_as_long_as_forge_asks_when_its_tokens_are_used_up(self):
        def limited():
            return forge.urllib.error.HTTPError("https://x", 429, "", {"Retry-After": "90"}, io.BytesIO(b'{"error":"rate_limited"}'))
        granted = contextlib.nullcontext(io.BytesIO(b'{"grants":[]}'))
        with patch.object(forge.urllib.request.OpenerDirector, "open", side_effect=[limited(), granted]), \
                patch.object(forge, "identity", return_value="jwt"), patch.object(forge.time, "sleep") as sleep:
            self.assertEqual(forge.forge(ENV, "grants", "grants"), {"grants": []})
        sleep.assert_called_once_with(90)
        with patch.object(forge.urllib.request.OpenerDirector, "open", side_effect=lambda *_, **__: (_ for _ in ()).throw(limited())), \
                patch.object(forge, "identity", return_value="jwt"), patch.object(forge.time, "sleep"), \
                patch.object(forge.time, "monotonic", side_effect=[0, 0, 90, 600]), \
                self.assertRaisesRegex(forge.Denied, "HTTP 429 rate_limited"):
            forge.forge(ENV, "grants", "grants")


if __name__ == "__main__":
    unittest.main()
