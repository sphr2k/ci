"""Check the settings go.yml derives, against the products that use it."""
import json
from pathlib import Path
import subprocess
import tempfile
import unittest

import go_targets

DIGEST = "sha256:" + "a" * 64


def settings(repository="sphr2k/neonops", directory=".", product="", cli="", images="", provider="", not_shipped=""):
    return go_targets.settings(repository, ".github/workflows/ci.yml", directory, product, cli, images, provider, not_shipped)


class Settings(unittest.TestCase):
    def test_one_image_belongs_to_the_repository(self):
        result = settings(images="./cmd/neonops")
        self.assertEqual((result["binary"], result["artifacts"], result["shared"]), ("neonops", "runtime", False))
        self.assertEqual(result["images"], [{"name": "", "target": "./cmd/neonops"}])

    def test_one_target_is_named_after_its_repository_or_product(self):
        self.assertEqual(settings("sphr2k/tool", cli="./cmd/app")["binary"], "tool")
        forge = settings("sphr2k/platform", "projects/forge", "forge", images="./cmd/forge")
        self.assertEqual((forge["binary"], forge["artifacts"]), ("forge", ""))
        self.assertEqual(forge["images"], [{"name": "forge", "target": "./cmd/forge"}])

    def test_several_targets_share_a_check_and_keep_their_names(self):
        result = settings("sphr2k/platform", "projects/platform", "platform", "./cmd/platformctl",
                          "./cmd/platform-operator ./cmd/platform-agent")
        self.assertEqual((result["binary"], result["artifacts"], result["shared"]), ("platformctl", "cli", True))
        self.assertEqual([image["name"] for image in result["images"]], ["platform-operator", "platform-agent"])
        self.assertEqual([(product["name"], product.get("kind")) for product in result["products"]],
                         [("platformctl", None), ("platform-operator", "image"), ("platform-agent", "image")])
        self.assertEqual(result["products"][0]["inputs"], [".github/workflows/ci.yml", "product.toml", "projects/platform/.golangci.yml"])

    def test_a_provider_is_released_on_its_own(self):
        result = settings("sphr2k/platform", "projects/quadlet-provider", "quadlet-provider", provider="quadlet")
        self.assertEqual((result["provider"], result["binary"]), ("quadlet", "terraform-provider-quadlet"))
        self.assertEqual((result["cli"], result["images"], result["artifacts"], result["shared"]), ("", [], "", False))
        self.assertEqual(settings(cli="./cmd/app")["provider"], "")

    def test_rejects_what_it_cannot_release(self):
        for values in ({}, {"cli": "./a ./b"}, {"images": "./a ./b"}, {"images": "./../a"}, {"images": "cmd/a"},
                       {"images": "./a", "directory": "../b"}, {"images": "./a", "not_shipped": "../b"},
                       {"product": "p", "images": "./a/x ./b/x"}, {"product": "P/x", "images": "./a"},
                       {"provider": "a/b"}, {"provider": "a", "images": "./a"}, {"provider": "a", "cli": "./a"}):
            with self.subTest(values), self.assertRaises(ValueError):
                settings(**values)

    def test_shipped_paths_select_product_changes_only(self):
        with tempfile.TemporaryDirectory() as work:
            def git(*args):
                return subprocess.check_output(["git", "-C", work, *args], text=True)
            files = ("go.mod", "cmd/app/main.go", "cmd/app/main_test.go", "README.md", "docs/a.txt", "config/a.yaml",
                     "mise.toml", ".golangci.yml", ".github/workflows/ci.yml")
            for directory in (".", "projects/forge"):
                for name in files:
                    path = Path(work, directory, name)
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.touch()
            git("init", "-q")
            git("add", ".")
            for directory, not_shipped, expected in (
                    (".", "projects", {"go.mod", "cmd/app/main.go", "config/a.yaml"}),
                    ("projects/forge", "config", {"projects/forge/go.mod", "projects/forge/cmd/app/main.go"})):
                paths = settings(directory=directory, images="./cmd/app", not_shipped=not_shipped)["shipped-paths"]
                self.assertEqual(set(git("ls-files", "--", *paths).split()), expected)


class Collect(unittest.TestCase):
    def test_separates_the_repository_image_from_named_ones(self):
        root = {"name": "", "image": "ghcr.io/sphr2k/neonops", "digest": DIGEST}
        self.assertEqual(go_targets.collect([{"name": ""}], [root]),
                         {"images": {}, "runtime-image": "ghcr.io/sphr2k/neonops", "runtime-digest": DIGEST})
        named = [{"name": name, "image": f"ghcr.io/sphr2k/platform/{name}", "digest": DIGEST} for name in ("a", "b")]
        self.assertEqual(go_targets.collect([{"name": "a"}, {"name": "b"}], named),
                         {"images": {"a": DIGEST, "b": DIGEST}, "runtime-image": "", "runtime-digest": ""})

    def test_rejects_missing_foreign_and_malformed_digests(self):
        record = {"name": "a", "image": "", "digest": DIGEST}
        for expected, records in (([{"name": "a"}, {"name": "b"}], [record]), ([], [record]),
                                  ([{"name": "a"}], [record, record]), ([{"name": "a"}], [{**record, "digest": ""}])):
            with self.subTest(records), self.assertRaises(ValueError):
                go_targets.collect(expected, records)

    def test_reads_artifacts_and_writes_outputs(self):
        with tempfile.TemporaryDirectory() as work:
            Path(work, "go-oci-candidate-a.json").write_text(json.dumps({"name": "a", "image": "", "digest": DIGEST}))
            output = Path(work, "output")
            go_targets.main(["collect", work], {"IMAGES": '[{"name":"a"}]', "GITHUB_OUTPUT": str(output)})
            self.assertIn("images=" + json.dumps({"a": DIGEST}), output.read_text().splitlines())


if __name__ == "__main__":
    unittest.main()
