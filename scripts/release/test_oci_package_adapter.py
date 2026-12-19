"""Unit tests for the shared OCI package, SPDX, and continuous release-record adapter."""

import copy
import hashlib
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import continuous
import finalize
import oci_package_adapter as adapter
import oci_record
import package_layout

REPO = "owner/app"
PIN_BUILD = "1" * 40
PIN_QUALIFY = "2" * 40
REV_1 = "a" * 40
REV_2 = "b" * 40
ARTIFACT_V1 = "application/vnd.example.worker.v1"
ARTIFACT_NOV = "application/vnd.example.bundle"


def make_policy(reuse_tests=None):
    if reuse_tests is None:
        reuse_tests = ["oci-previous-release"]
    return {
        "qualifiers": {adapter.QUALIFY_WORKFLOW: [PIN_QUALIFY]},
        "components": {
            "alpha": {
                "kind": "oci",
                "repository": f"ghcr.io/{REPO}/alpha",
                "artifactType": ARTIFACT_V1,
                "builders": {adapter.BUILD_WORKFLOW: [PIN_BUILD]},
                "buildTests": ["oci-package-build"],
                "qualificationTests": ["oci-inventory"],
                "reuseTests": list(reuse_tests),
            },
            "beta": {
                "kind": "oci",
                "repository": f"ghcr.io/{REPO}/beta",
                "artifactType": ARTIFACT_NOV,
                "builders": {adapter.BUILD_WORKFLOW: [PIN_BUILD]},
                "buildTests": ["oci-package-build"],
                "qualificationTests": ["oci-inventory"],
                "reuseTests": list(reuse_tests),
            },
        },
    }


def make_qualification(run_id="100", attempt="1", revision=PIN_QUALIFY):
    return {
        "workflow": adapter.QUALIFY_WORKFLOW,
        "revision": revision,
        "runId": run_id,
        "runAttempt": attempt,
    }


def builder_env(base_path, source_revision, *, run_id="100", attempt="1", builder_sha=PIN_BUILD):
    return {
        "PATH": base_path,
        "GITHUB_ACTIONS": "true",
        "GITHUB_REPOSITORY": REPO,
        "GITHUB_REF": "refs/heads/main",
        "GITHUB_REF_PROTECTED": "true",
        "GITHUB_SHA": source_revision,
        "GITHUB_RUN_ID": run_id,
        "GITHUB_RUN_ATTEMPT": attempt,
        "OCI_BUILD_JOB_WORKFLOW_REF": f"{adapter.BUILD_WORKFLOW}@{builder_sha}",
        "OCI_BUILD_JOB_WORKFLOW_SHA": builder_sha,
    }


def write_json(path: Path, data: object) -> Path:
    path.write_text(json.dumps(data, indent=2), encoding="utf-8")
    return path


def git_run(repo_dir: Path, *args: str) -> str:
    return subprocess.check_output(["git", "-C", str(repo_dir), *args], text=True).strip()


def init_clean_git_repo(repo_dir: Path) -> str:
    repo_dir.mkdir(parents=True, exist_ok=True)
    git_run(repo_dir, "init", "-b", "main")
    git_run(repo_dir, "config", "user.name", "Test")
    git_run(repo_dir, "config", "user.email", "test@example.invalid")
    pkg_dir = repo_dir / "services" / "alpha"
    pkg_dir.mkdir(parents=True)
    (pkg_dir / "package.json").write_text('{"name":"alpha","version":"1.0.0"}\n', encoding="utf-8")
    (pkg_dir / "bun.lock").write_text('{"lockfileVersion":0}\n', encoding="utf-8")
    git_run(repo_dir, "add", ".")
    git_run(repo_dir, "commit", "-m", "initial")
    return git_run(repo_dir, "rev-parse", "HEAD")


def commit_change(repo_dir: Path, rel_path: str, content: str, message: str) -> str:
    target = repo_dir / rel_path
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(content, encoding="utf-8")
    git_run(repo_dir, "add", rel_path)
    git_run(repo_dir, "commit", "-m", message)
    return git_run(repo_dir, "rev-parse", "HEAD")


def install_stub_syft(bin_dir: Path, log_file: Path, *, mode: str = "normal") -> None:
    bin_dir.mkdir(parents=True, exist_ok=True)
    script = bin_dir / "syft"
    script.write_text(
        f"""#!/usr/bin/env python3
import json, pathlib, sys

args = sys.argv[1:]
log = pathlib.Path({str(log_file)!r})
with log.open("a", encoding="utf-8") as handle:
    handle.write(json.dumps(args) + "\\n")

target = next(a[4:] for a in args if a.startswith("dir:"))
name = args[args.index("--source-name") + 1] if "--source-name" in args else "unknown"
target_path = pathlib.Path(target)
has_input = (target_path / "input" / "package.json").is_file()

if {mode!r} == "leak-credential":
    doc = {{
        "spdxVersion": "SPDX-2.3",
        "name": name,
        "packages": [{{
            "name": "dep",
            "versionInfo": "1.2.3",
            "sourceInfo": f"{{target}}/bundle/index.js",
            "downloadLocation": "https://user:ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa@example.invalid/pkg.tgz",
            "externalRefs": [{{"referenceType": "purl", "referenceLocator": "pkg:npm/dep@1.2.3"}}],
        }}],
    }}
elif {mode!r} == "leak-abs-path":
    doc = {{
        "spdxVersion": "SPDX-2.3",
        "name": name,
        "packages": [{{
            "name": "dep",
            "versionInfo": "1.2.3",
            "sourceInfo": "/Users/developer/private/checkout/package.json",
            "externalRefs": [{{"referenceType": "purl", "referenceLocator": "pkg:npm/dep@1.2.3"}}],
        }}],
    }}
else:
    source_info = (
        f"acquired from /input/package.json and {{target}}/bundle/app.js"
        if has_input
        else f"acquired from /bundle/app.js"
    )
    doc = {{
        "spdxVersion": "SPDX-2.3",
        "name": name,
        "creationInfo": {{"creators": ["Tool: syft-1.57.2"]}},
        "files": [{{"fileName": f"{{target}}/bundle/app.js"}}],
        "packages": [{{
            "name": f"{{name}}-dep",
            "versionInfo": "1.2.3",
            "sourceInfo": source_info,
            "externalRefs": [{{"referenceType": "purl", "referenceLocator": f"pkg:npm/{{name}}-dep@1.2.3"}}],
        }}],
    }}

sys.stdout.write(json.dumps(doc))
""",
        encoding="utf-8",
    )
    script.chmod(0o755)


class OciPackageAdapterTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.repo_dir = self.root / "repo"
        self.rev1 = init_clean_git_repo(self.repo_dir)
        self.bin_dir = self.root / "bin"
        self.syft_log = self.root / "syft.log"
        install_stub_syft(self.bin_dir, self.syft_log)
        self.path_with_stub = f"{self.bin_dir}{os.pathsep}{os.environ['PATH']}"
        self.policy = make_policy()
        self.policy_path = write_json(self.root / "policy.json", self.policy)

    def _stage_fresh(self, staged_dir: Path, key_alpha: str, key_beta: str, *, origin_mode: bool = False):
        staged_dir.mkdir(parents=True, exist_ok=True)
        # alpha uses <name>/files/... layout + spdxSourceDir
        alpha_files = staged_dir / "alpha" / "files"
        (alpha_files / "sub").mkdir(parents=True)
        (alpha_files / "app.js").write_text("console.log('alpha');\n", encoding="utf-8")
        (alpha_files / "sub" / "run.sh").write_text("#!/bin/sh\necho ok\n", encoding="utf-8")
        (alpha_files / "sub" / "run.sh").chmod(0o755)

        # beta uses <name>/... layout directly without spdxSourceDir
        beta_dir = staged_dir / "beta"
        beta_dir.mkdir(parents=True)
        (beta_dir / "app.js").write_text("console.log('beta');\n", encoding="utf-8")

        if origin_mode:
            write_json(
                staged_dir / adapter.BUILD_ORIGIN_FILE,
                {
                    "sourceRevision": self.rev1,
                    "cacheScope": adapter.DEFAULT_CACHE_SCOPE,
                    "components": {
                        "alpha": {"buildKey": key_alpha, "spdxSourceDir": "services/alpha"},
                        "beta": {"buildKey": key_beta},
                    },
                },
            )
        else:
            write_json(staged_dir / "alpha.json", {"buildKey": key_alpha, "spdxSourceDir": "services/alpha"})
            write_json(staged_dir / "beta.json", {"buildKey": key_beta})

    def test_fresh_multi_component_assembly_and_layout_compatibility(self):
        staged = self.root / "staged"
        self._stage_fresh(staged, "a" * 64, "b" * 64, origin_mode=False)
        qual_path = write_json(self.root / "qualification.json", make_qualification())
        output = self.root / "out"
        env = builder_env(self.path_with_stub, self.rev1)

        with patch.dict(os.environ, env, clear=False):
            adapter.main([
                "assemble",
                "--source-root", str(self.repo_dir),
                "--staged", str(staged),
                "--output", str(output),
                "--policy", str(self.policy_path),
                "--qualification", str(qual_path),
            ])

        record = continuous.read_record((output / "record.json").read_bytes())
        continuous.validate_record(REPO, record, self.policy)
        self.assertEqual((output / "record.json").read_text(encoding="utf-8"), finalize.record_text(record))

        inventories = package_layout.validate(output, record, self.policy)
        self.assertEqual(set(inventories), {"alpha", "beta"})

        oci_layout = json.loads((output / "layout" / "oci-layout").read_text(encoding="utf-8"))
        self.assertEqual(oci_layout, {"imageLayoutVersion": "1.0.0"})
        index = json.loads((output / "layout" / "index.json").read_text(encoding="utf-8"))
        self.assertEqual(
            [m["annotations"][package_layout.REF_NAME] for m in index["manifests"]],
            ["alpha", "beta"],
        )

        # Verify derived layer media types and manifest contents.
        blobs = output / "layout" / "blobs" / "sha256"
        alpha_manifest = json.loads((blobs / record["artifacts"]["alpha"]["digest"][7:]).read_text(encoding="utf-8"))
        beta_manifest = json.loads((blobs / record["artifacts"]["beta"]["digest"][7:]).read_text(encoding="utf-8"))
        self.assertEqual(alpha_manifest["layers"][0]["mediaType"], "application/vnd.example.worker.layer.v1.tar+gzip")
        self.assertEqual(beta_manifest["layers"][0]["mediaType"], "application/vnd.example.bundle.layer.tar+gzip")

        # Verify SPDX sanitization and cache-evidence embedding.
        alpha_spdx = json.loads((output / "spdx" / "alpha.spdx.json").read_text(encoding="utf-8"))
        self.assertIn("input/package.json", alpha_spdx["packages"][0]["sourceInfo"])
        self.assertNotIn(str(self.root), json.dumps(alpha_spdx))
        self.assertEqual(alpha_spdx["files"][0]["fileName"], "bundle/app.js")
        evidence = adapter._read_cache_evidence(alpha_spdx.get("comment"))
        self.assertEqual(
            evidence,
            {
                "component": "alpha",
                "sourceRevision": self.rev1,
                "manifestDigest": record["artifacts"]["alpha"]["digest"],
                "buildKey": "a" * 64,
                "cacheScope": adapter.DEFAULT_CACHE_SCOPE,
            },
        )

        syft_calls = [json.loads(line) for line in self.syft_log.read_text(encoding="utf-8").splitlines()]
        self.assertEqual(len(syft_calls), 2)

        # Verify bundle also passes package_build.unpack when archived as ustar.
        import package_build
        transfer = self.root / "transfer"
        transfer.mkdir()
        with tarfile.open(transfer / "packages.tar", "w", format=tarfile.USTAR_FORMAT) as archive:
            for part in ("layout", "spdx", "record.json"):
                archive.add(output / part, arcname=part)
        unpacked = self.root / "unpacked"
        unpacked.mkdir()
        digest = package_build.unpack(transfer, unpacked, None)
        self.assertEqual(len(digest), 64)
        self.assertEqual(package_layout.validate(unpacked, record, self.policy), inventories)

    def test_layer_media_type_override_and_destination_guards(self):
        staged = self.root / "staged"
        self._stage_fresh(staged, "a" * 64, "b" * 64)
        custom_media = "application/vnd.example.custom.layer.tar+gzip"
        out = self.root / "out-custom"
        rec = adapter.assemble_packages(
            self.repo_dir,
            staged,
            out,
            self.policy,
            make_qualification(),
            layer_media_type=custom_media,
            env=builder_env(self.path_with_stub, self.rev1),
        )
        manifest_path = out / "layout/blobs/sha256" / rec["artifacts"]["alpha"]["digest"][7:]
        manifest = json.loads(manifest_path.read_bytes())
        self.assertEqual(manifest["layers"][0]["mediaType"], custom_media)

        with self.assertRaisesRegex(ValueError, "destination already exists"):
            adapter.assemble_packages(
                self.repo_dir,
                staged,
                out,
                self.policy,
                make_qualification(),
                env=builder_env(self.path_with_stub, self.rev1),
            )

        rev2 = commit_change(self.repo_dir, "README.md", "updated\n", "bump")
        empty_cache = self.root / "empty-cache"
        empty_cache.mkdir()
        restored = adapter.restore_previous_packages(out, empty_cache, self.policy, rev2)
        self.assertEqual(set(restored["components"]), {"alpha", "beta"})
        with self.assertRaisesRegex(ValueError, "destination already exists"):
            adapter.restore_previous_packages(out, empty_cache, self.policy, rev2)

    @unittest.skipUnless(shutil.which("oras"), "requires ORAS")
    def test_assembled_layout_readable_by_oras(self):
        staged = self.root / "staged"
        self._stage_fresh(staged, "a" * 64, "b" * 64, origin_mode=True)
        record = adapter.assemble_packages(
            source_root=self.repo_dir,
            staged=staged,
            output=self.root / "out",
            policy=self.policy,
            qualification=make_qualification(),
            env=builder_env(self.path_with_stub, self.rev1),
        )
        for name in ("alpha", "beta"):
            resolved = subprocess.check_output(
                ["oras", "resolve", "--oci-layout", f"{self.root / 'out' / 'layout'}:{name}"],
                text=True,
            ).strip()
            self.assertEqual(resolved, record["artifacts"][name]["digest"])

    def test_deterministic_tar_gz_layer_across_repeated_runs(self):
        staged1 = self.root / "staged1"
        staged2 = self.root / "staged2"
        self._stage_fresh(staged1, "a" * 64, "b" * 64)
        self._stage_fresh(staged2, "a" * 64, "b" * 64)

        # Mutate timestamps and extra group/world read permissions on staged2 to verify normalization.
        for path in staged2.rglob("*"):
            os.utime(path, (1234567890, 1234567890))
            if path.is_file() and not (path.stat().st_mode & 0o111):
                path.chmod(0o600)

        out1 = self.root / "out1"
        out2 = self.root / "out2"
        env = builder_env(self.path_with_stub, self.rev1)
        rec1 = adapter.assemble_packages(self.repo_dir, staged1, out1, self.policy, make_qualification(), env=env)
        rec2 = adapter.assemble_packages(self.repo_dir, staged2, out2, self.policy, make_qualification(), env=env)

        self.assertEqual(rec1, rec2)
        for name in ("alpha", "beta"):
            m1 = json.loads((out1 / "layout/blobs/sha256" / rec1["artifacts"][name]["digest"][7:]).read_bytes())
            m2 = json.loads((out2 / "layout/blobs/sha256" / rec2["artifacts"][name]["digest"][7:]).read_bytes())
            self.assertEqual(m1["layers"][0]["digest"], m2["layers"][0]["digest"])
            layer_path = out1 / "layout/blobs/sha256" / m1["layers"][0]["digest"][7:]
            with tarfile.open(layer_path, "r:gz") as tar:
                members = tar.getmembers()
                self.assertEqual([m.name for m in members], sorted(m.name for m in members))
                for member in members:
                    self.assertEqual((member.uid, member.gid, member.uname, member.gname, member.mtime), (0, 0, "", "", 0))
                    if member.isdir():
                        self.assertEqual(member.mode, 0o755)
                    elif member.name == "sub/run.sh":
                        self.assertEqual(member.mode, 0o755)
                    else:
                        self.assertEqual(member.mode, 0o644)

    def test_previous_release_cache_reuse_skips_syft_for_unchanged_component(self):
        staged1 = self.root / "staged1"
        self._stage_fresh(staged1, "a" * 64, "b" * 64)
        out1 = self.root / "out1"
        rec1 = adapter.assemble_packages(
            self.repo_dir,
            staged1,
            out1,
            self.policy,
            make_qualification(run_id="100", attempt="1"),
            env=builder_env(self.path_with_stub, self.rev1, run_id="100", attempt="1"),
        )
        self.syft_log.unlink()

        rev2 = commit_change(self.repo_dir, "README.md", "updated\n", "bump")
        cache_dir = self.root / "cache"
        with patch.dict(os.environ, {"PATH": self.path_with_stub}, clear=False):
            adapter.main([
                "restore-cache",
                "--previous", str(out1),
                "--cache-out", str(cache_dir),
                "--policy", str(self.policy_path),
                "--source-revision", rev2,
            ])

        cache_meta = json.loads((cache_dir / "cache.json").read_text(encoding="utf-8"))
        self.assertEqual(set(cache_meta["components"]), {"alpha", "beta"})
        self.assertEqual(cache_meta["components"]["alpha"]["buildKey"], "a" * 64)
        self.assertEqual(cache_meta["components"]["alpha"]["manifest"]["digest"], rec1["artifacts"]["alpha"]["digest"])
        self.assertEqual(cache_meta["components"]["alpha"]["build"]["sourceRevision"], self.rev1)
        self.assertTrue(Path(cache_meta["components"]["alpha"]["spdx"]).is_file())

        # On rev2: alpha is unchanged (and omits staged/alpha payload!), beta changed buildKey.
        staged2 = self.root / "staged2"
        staged2.mkdir()
        write_json(staged2 / "alpha.json", {"buildKey": "a" * 64})
        (staged2 / "beta").mkdir()
        (staged2 / "beta" / "app.js").write_text("console.log('beta v2');\n", encoding="utf-8")
        write_json(staged2 / "beta.json", {"buildKey": "c" * 64})

        out2 = self.root / "out2"
        rec2 = adapter.assemble_packages(
            self.repo_dir,
            staged2,
            out2,
            self.policy,
            make_qualification(run_id="101", attempt="1"),
            previous=out1,
            env=builder_env(self.path_with_stub, rev2, run_id="101", attempt="1"),
        )
        continuous.validate_record(REPO, rec2, self.policy)
        package_layout.validate(out2, rec2, self.policy)

        # Syft was called only once (for beta, never for alpha).
        syft_calls = [json.loads(line) for line in self.syft_log.read_text(encoding="utf-8").splitlines()]
        self.assertEqual(len(syft_calls), 1)
        self.assertEqual(syft_calls[0][syft_calls[0].index("--source-name") + 1], "beta")

        # Alpha kept exact original manifest, build provenance, and SPDX bytes.
        self.assertEqual(rec2["artifacts"]["alpha"], rec1["artifacts"]["alpha"])
        self.assertEqual(
            (out2 / "spdx" / "alpha.spdx.json").read_bytes(),
            (out1 / "spdx" / "alpha.spdx.json").read_bytes(),
        )
        # Beta has new revision and new runId.
        self.assertEqual(rec2["artifacts"]["beta"]["build"]["sourceRevision"], rev2)
        self.assertEqual(rec2["artifacts"]["beta"]["build"]["signer"]["runId"], "101")
        self.assertNotEqual(rec2["artifacts"]["beta"]["digest"], rec1["artifacts"]["beta"]["digest"])

    def test_supports_legacy_worker_cache_evidence_and_skips_when_reuse_disallowed(self):
        staged1 = self.root / "staged1"
        self._stage_fresh(staged1, "a" * 64, "b" * 64)
        out1 = self.root / "out1"
        rec1 = adapter.assemble_packages(
            self.repo_dir, staged1, out1, self.policy, make_qualification(),
            env=builder_env(self.path_with_stub, self.rev1),
        )
        # Rewrite alpha's SPDX comment using legacy mcp-gateway-frozen-build-v1 format and re-sync record/index?
        # Keep manifest digest unchanged, only rewrite SPDX comment to legacy marker.
        alpha_spdx_path = out1 / "spdx" / "alpha.spdx.json"
        alpha_spdx = json.loads(alpha_spdx_path.read_text(encoding="utf-8"))
        alpha_spdx["comment"] = "mcp-gateway-frozen-build-v1 " + json.dumps({
            "worker": "alpha",
            "sourceRevision": self.rev1,
            "manifestDigest": rec1["artifacts"]["alpha"]["digest"],
            "buildKey": "a" * 64,
            "cacheScope": adapter.DEFAULT_CACHE_SCOPE,
        })
        alpha_spdx_path.write_text(json.dumps(alpha_spdx), encoding="utf-8")

        rev2 = commit_change(self.repo_dir, "README.md", "updated\n", "bump")
        policy_no_reuse = make_policy(reuse_tests=[])
        restored = adapter.restore_previous_packages(out1, self.root / "cache-no-reuse", policy_no_reuse, rev2)
        self.assertEqual(restored["components"], {})

        restored_ok = adapter.restore_previous_packages(out1, self.root / "cache-ok", self.policy, rev2)
        self.assertEqual(restored_ok["components"]["alpha"]["buildKey"], "a" * 64)

    def test_same_source_rerun_and_cache_scope_mismatch_refuse_reuse(self):
        staged1 = self.root / "staged1"
        self._stage_fresh(staged1, "a" * 64, "b" * 64)
        out1 = self.root / "out1"
        adapter.assemble_packages(
            self.repo_dir, staged1, out1, self.policy, make_qualification(),
            env=builder_env(self.path_with_stub, self.rev1),
        )

        # Same-source rerun: restore-cache refuses reuse.
        same_source = adapter.restore_previous_packages(out1, self.root / "cache-same", self.policy, self.rev1)
        self.assertEqual(same_source["components"], {})

        # Assemble on same-source rerun rebuilds fresh (calls syft for both).
        self.syft_log.unlink()
        out_rerun = self.root / "out-rerun"
        adapter.assemble_packages(
            self.repo_dir,
            staged1,
            out_rerun,
            self.policy,
            make_qualification(run_id="102", attempt="1"),
            previous=out1,
            env=builder_env(self.path_with_stub, self.rev1, run_id="102", attempt="1"),
        )
        syft_calls = [json.loads(line) for line in self.syft_log.read_text(encoding="utf-8").splitlines()]
        self.assertEqual(len(syft_calls), 2)

        # Different cacheScope: restore-cache refuses reuse even on a newer commit.
        rev2 = commit_change(self.repo_dir, "README.md", "updated\n", "bump")
        diff_scope = adapter.restore_previous_packages(
            out1, self.root / "cache-scope", self.policy, rev2, cache_scope="other-scope"
        )
        self.assertEqual(diff_scope["components"], {})

    def test_fail_closed_on_tampered_previous_packages(self):
        staged1 = self.root / "staged1"
        self._stage_fresh(staged1, "a" * 64, "b" * 64)
        out1 = self.root / "out1"
        rec1 = adapter.assemble_packages(
            self.repo_dir, staged1, out1, self.policy, make_qualification(),
            env=builder_env(self.path_with_stub, self.rev1),
        )
        rev2 = commit_change(self.repo_dir, "README.md", "updated\n", "bump")

        # 1. Tampered blob digest.
        tampered_blob_dir = self.root / "tamper-blob"
        shutil.copytree(out1, tampered_blob_dir)
        manifest_hex = rec1["artifacts"]["alpha"]["digest"][7:]
        manifest_obj = json.loads((tampered_blob_dir / "layout/blobs/sha256" / manifest_hex).read_bytes())
        layer_hex = manifest_obj["layers"][0]["digest"][7:]
        layer_file = tampered_blob_dir / "layout/blobs/sha256" / layer_hex
        layer_file.write_bytes(b"X" * layer_file.stat().st_size)
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            adapter.restore_previous_packages(tampered_blob_dir, self.root / "c1", self.policy, rev2)

        # 2. Mismatched SPDX manifestDigest.
        tampered_spdx_dir = self.root / "tamper-spdx"
        shutil.copytree(out1, tampered_spdx_dir)
        spdx_file = tampered_spdx_dir / "spdx" / "alpha.spdx.json"
        spdx_doc = json.loads(spdx_file.read_bytes())
        spdx_doc["comment"] = adapter.CACHE_MARKER + json.dumps({
            "component": "alpha",
            "sourceRevision": self.rev1,
            "manifestDigest": "sha256:" + "f" * 64,
            "buildKey": "a" * 64,
            "cacheScope": adapter.DEFAULT_CACHE_SCOPE,
        })
        spdx_file.write_text(json.dumps(spdx_doc), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "differs from the release record"):
            adapter.restore_previous_packages(tampered_spdx_dir, self.root / "c2", self.policy, rev2)

        # 3. Duplicate buildKey across previous components.
        dup_key_dir = self.root / "dup-key"
        shutil.copytree(out1, dup_key_dir)
        beta_spdx_file = dup_key_dir / "spdx" / "beta.spdx.json"
        beta_spdx = json.loads(beta_spdx_file.read_bytes())
        beta_spdx["comment"] = adapter.CACHE_MARKER + json.dumps({
            "component": "beta",
            "sourceRevision": self.rev1,
            "manifestDigest": rec1["artifacts"]["beta"]["digest"],
            "buildKey": "a" * 64,
            "cacheScope": adapter.DEFAULT_CACHE_SCOPE,
        })
        beta_spdx_file.write_text(json.dumps(beta_spdx), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "duplicate previous buildKey"):
            adapter.restore_previous_packages(dup_key_dir, self.root / "c3", self.policy, rev2)

        # 4. Inventory mismatch with policy.
        bad_policy = make_policy()
        del bad_policy["components"]["beta"]
        with self.assertRaisesRegex(ValueError, "incomplete or unexpected release components"):
            adapter.restore_previous_packages(out1, self.root / "c4", bad_policy, rev2)

    def test_fail_closed_on_unsafe_staged_inputs_and_contexts(self):
        # 1. Symlink in staged payload.
        staged_sym = self.root / "staged-sym"
        self._stage_fresh(staged_sym, "a" * 64, "b" * 64)
        (staged_sym / "beta" / "link.js").symlink_to(staged_sym / "beta" / "app.js")
        with self.assertRaisesRegex(ValueError, "symlinks are not allowed"):
            adapter.assemble_packages(
                self.repo_dir, staged_sym, self.root / "out-sym", self.policy, make_qualification(),
                env=builder_env(self.path_with_stub, self.rev1),
            )

        # 2. FIFO special file in staged payload.
        staged_fifo = self.root / "staged-fifo"
        self._stage_fresh(staged_fifo, "a" * 64, "b" * 64)
        os.mkfifo(staged_fifo / "beta" / "pipe")
        with self.assertRaisesRegex(ValueError, "special files are not allowed"):
            adapter.assemble_packages(
                self.repo_dir, staged_fifo, self.root / "out-fifo", self.policy, make_qualification(),
                env=builder_env(self.path_with_stub, self.rev1),
            )

        # 3. Duplicate buildKey in staged metadata.
        staged_dup = self.root / "staged-dup"
        self._stage_fresh(staged_dup, "a" * 64, "a" * 64)
        with self.assertRaisesRegex(ValueError, "duplicate staged buildKey"):
            adapter.assemble_packages(
                self.repo_dir, staged_dup, self.root / "out-dup", self.policy, make_qualification(),
                env=builder_env(self.path_with_stub, self.rev1),
            )

        # 4. spdxSourceDir escaping source root.
        staged_esc = self.root / "staged-esc"
        self._stage_fresh(staged_esc, "a" * 64, "b" * 64)
        write_json(staged_esc / "alpha.json", {"buildKey": "a" * 64, "spdxSourceDir": "../../etc"})
        with self.assertRaisesRegex(ValueError, "inside --source-root"):
            adapter.assemble_packages(
                self.repo_dir, staged_esc, self.root / "out-esc", self.policy, make_qualification(),
                env=builder_env(self.path_with_stub, self.rev1),
            )

        # 5. Dirty git checkout.
        staged_ok = self.root / "staged-ok"
        self._stage_fresh(staged_ok, "a" * 64, "b" * 64)
        (self.repo_dir / "untracked.txt").write_text("dirty\n", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "clean"):
            adapter.assemble_packages(
                self.repo_dir, staged_ok, self.root / "out-dirty", self.policy, make_qualification(),
                env=builder_env(self.path_with_stub, self.rev1),
            )
        (self.repo_dir / "untracked.txt").unlink()

        # 6. Untrusted or non-protected-main Actions builder context.
        for key, bad_val in (
            ("GITHUB_REF", "refs/heads/feature"),
            ("GITHUB_REF_PROTECTED", "false"),
            ("OCI_BUILD_JOB_WORKFLOW_REF", f"evil/ci/.github/workflows/build.yml@{PIN_BUILD}"),
            ("GITHUB_SHA", "f" * 40),
        ):
            bad_env = builder_env(self.path_with_stub, self.rev1)
            bad_env[key] = bad_val
            with self.subTest(key=key), self.assertRaises(ValueError):
                adapter.assemble_packages(
                    self.repo_dir, staged_ok, self.root / f"out-{key}", self.policy, make_qualification(),
                    env=bad_env,
                )

        # 7. Unstripped local path leak or credential in syft output.
        for mode, msg in (("leak-abs-path", "local path leak"), ("leak-credential", "local path leak or credential")):
            leak_bin = self.root / f"bin-{mode}"
            install_stub_syft(leak_bin, self.root / f"{mode}.log", mode=mode)
            leak_env = builder_env(f"{leak_bin}{os.pathsep}{os.environ['PATH']}", self.rev1)
            with self.subTest(mode=mode), self.assertRaisesRegex(ValueError, msg):
                adapter.assemble_packages(
                    self.repo_dir, staged_ok, self.root / f"out-{mode}", self.policy, make_qualification(),
                    env=leak_env,
                )


    def test_stage_spdx_inputs_skips_gitlink_submodules(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "repo"
            staged = Path(tmp) / "staged"
            payload = staged / "worker-a"
            scan = Path(tmp) / "scan"
            root.mkdir()
            payload.mkdir(parents=True)
            (payload / "index.js").write_text("export default {};\n", encoding="utf-8")
            (root / "workers" / "worker-a").mkdir(parents=True)
            (root / "workers" / "worker-a" / "package.json").write_text('{"name":"a","version":"1.0.0"}\n', encoding="utf-8")

            def fake_git(src_root: Path, *args: str) -> bytes:
                if args[:3] == ("ls-tree", "-r", "-z"):
                    return (
                        b"100644 blob " + b"a" * 40 + b"\tworkers/worker-a/package.json\x00"
                        + b"160000 commit " + b"b" * 40 + b"\tworkers/worker-a/upstreams/sub\x00"
                    )
                if args == ("show", "HEAD:workers/worker-a/package.json"):
                    return b'{"name":"a","version":"1.0.0"}\n'
                raise AssertionError(f"unexpected git call: {args}")

            with unittest.mock.patch.object(adapter, "_git", side_effect=fake_git):
                adapter._stage_spdx_inputs(root, staged, payload, "workers/worker-a", scan)

            self.assertTrue((scan / "input" / "package.json").is_file())
            self.assertFalse((scan / "input" / "upstreams" / "sub").exists())


if __name__ == "__main__":
    unittest.main()
