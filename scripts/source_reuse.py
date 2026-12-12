"""Validate already authenticated source-check evidence before reuse."""

import os
import re

HEX = re.compile(r"^[0-9a-f]{40}$")


def matches(proof, expected, verified, repo, run, attempt):
    """Return False for any incomplete, foreign or mismatched evidence."""
    if not isinstance(proof, dict) or set(proof) != {
        "schema", "tree", "directory", "checker", "runner", "suites", "commit", "run", "attempt"
    }:
        return False
    if not isinstance(proof["runner"], str) or not re.fullmatch(r"ubuntu24:[A-Za-z0-9._-]+", proof["runner"]):
        return False
    if proof["schema"] != 1 or not all(isinstance(proof[k], str) and HEX.fullmatch(proof[k]) for k in ("tree", "checker", "commit")):
        return False
    if proof["run"] != str(run) or proof["attempt"] != str(attempt):
        return False
    if proof["suites"] != ["analysis", "race"]:
        return False
    if any(proof.get(key) != expected.get(key) for key in ("tree", "directory", "checker", "runner")):
        return False
    invocation = f"https://github.com/{repo}/actions/runs/{run}/attempts/{attempt}"
    try:
        return any(item["verificationResult"]["signature"]["certificate"]["runInvocationURI"] == invocation
                   for item in verified)
    except (KeyError, TypeError):
        return False


def main(*, legacy_receipt=False):
    import sys
    import json
    import pathlib
    import subprocess
    import tempfile
    import zipfile

    def api(path):
        data = subprocess.check_output(["gh", "api", path], timeout=30)
        return json.loads(data)

    repo = os.environ["GITHUB_REPOSITORY"]
    sha = os.environ["GITHUB_SHA"]
    expected = {"tree": os.environ["SOURCE_TREE"], "directory": os.environ["DIRECTORY"],
                "checker": os.environ["SHARED_REVISION"], "runner": os.environ["RUNNER_IMAGE"]}
    # Absence, errors and unverifiable evidence all preserve the normal source checks.
    try:
        pulls = api(f"repos/{repo}/commits/{sha}/pulls?per_page=100")
        for pr in pulls[:20]:
            if pr.get("merged_at") is None or pr.get("merge_commit_sha") != sha:
                continue
            number = pr["number"]
            runs = api(f"repos/{repo}/actions/runs?event=pull_request&head_sha={pr['head']['sha']}&per_page=100")
            for run in runs["workflow_runs"][:100]:
                if run["status"] != "completed" or run["conclusion"] != "success":
                    continue
                if not any(item["number"] == number for item in run.get("pull_requests", [])):
                    continue
                run_id, attempt = run["id"], run["run_attempt"]
                artifacts = api(f"repos/{repo}/actions/runs/{run_id}/artifacts?per_page=100")
                found = [a for a in artifacts["artifacts"] if a["name"] == f"go-source-proof-{attempt}" and not a["expired"]]
                if len(found) != 1 or found[0]["size_in_bytes"] > 65536:
                    continue
                with tempfile.TemporaryDirectory() as temp:
                    path = pathlib.Path(temp)
                    blob = subprocess.check_output(["gh", "api", f"repos/{repo}/actions/artifacts/{found[0]['id']}/zip"], timeout=30)
                    if len(blob) > 65536:
                        continue
                    archive = path / "proof.zip"
                    archive.write_bytes(blob)
                    with zipfile.ZipFile(archive) as z:
                        if z.namelist() != ["source-proof.json"] or z.getinfo("source-proof.json").file_size > 8192:
                            continue
                        raw = z.read("source-proof.json")
                    proof = json.loads(raw)
                    if not isinstance(proof, dict) or not isinstance(proof.get("commit"), str) or not HEX.fullmatch(proof["commit"]):
                        continue
                    proof_path = path / "source-proof.json"
                    proof_path.write_bytes(raw)
                    cmd = [sys.executable, str(pathlib.Path(__file__).with_name("registry_verify.py")),
                           "--file", str(proof_path), "--repo", repo,
                           "--source", proof["commit"], "--ref", f"refs/pull/{number}/merge",
                           "--workflow", "sphr2k/ci/.github/workflows/go-product.yml",
                           "--revision", expected["checker"], "--run", str(run_id), "--attempt", str(attempt)]
                    if legacy_receipt:
                        cmd.append("--legacy-receipt")
                    verified = json.loads(subprocess.check_output(cmd, timeout=60, stderr=subprocess.DEVNULL))
                    if matches(proof, expected, verified, repo, run_id, attempt):
                        print(f"Reused authenticated source checks from PR #{number}, run {run_id}, attempt {attempt}.")
                        return True
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError, zipfile.BadZipFile):
        pass
    print("No verifiable matching source proof; running source checks.")
    return False


if __name__ == "__main__":
    import argparse
    parser = argparse.ArgumentParser()
    parser.add_argument("--legacy-receipt", action="store_true")
    args = parser.parse_args()
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        output.write(f"reuse={'true' if main(legacy_receipt=args.legacy_receipt) else 'false'}\n")
