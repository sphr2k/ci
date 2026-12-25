import json
import unittest

import product


class Select(unittest.TestCase):
    def chosen(self, *args):
        """Name what a run does, without the settings."""
        return {name: [entry.get("product") or entry.get("name", "") for entry in value] if isinstance(value, list) else True
                for name, value in product.select(*args).items() if value}

    def test_a_worker_repository_needs_no_settings(self):
        jobs = product.select({}, ["cloudflare.config.ts", "docker-bake.hcl"], "push", None)
        self.assertEqual({name for name, value in jobs.items() if value}, {"workers"})
        self.assertEqual(json.loads(jobs["workers"]["shipped-paths"])[0], ".")

    def test_workers_with_an_image_and_scheduled_data(self):
        settings = {"shipped": ["workers"], "image": {"name": "media", "bake-file": "workers/media/docker-bake.hcl",
                                                      "smoke": ["python3", "/app/smoke.py"]},
                    "data": [{"name": "index", "directory": "pipelines/index"}]}
        files = ["workers/media/cloudflare.config.ts"]
        self.assertEqual(self.chosen(settings, files, "push", None), {"workers": True})
        self.assertEqual(self.chosen(settings, files, "schedule", None), {"data": ["index"]})
        self.assertEqual(self.chosen(settings, files, "pull_request", ["workers/a.ts"]), {"workers": True})
        self.assertEqual(self.chosen(settings, files, "pull_request", ["pipelines/index/a.py"]), {"workers": True, "data": ["index"]})
        self.assertEqual(product.select(settings, files, "push", None)["workers"] | {"shipped-paths": ""}, {
            "image": "media", "image-bake-file": "workers/media/docker-bake.hcl", "image-smoke-entrypoint": "python3",
            "image-smoke-argument": "/app/smoke.py", "shipped-paths": ""})

    def test_a_pull_request_runs_only_the_go_products_it_touches(self):
        settings = {"go": [{"product": "forge", "directory": "projects/forge", "images": ["./cmd/forge"]},
                           {"product": "platform", "directory": "projects/platform", "cli": "./cmd/ctl", "images": ["./a", "./b"]}]}
        for changed, expected in ((["projects/forge/main.go"], ["forge"]), (["projects/forge-other/a"], None),
                                  (["product.toml"], ["forge", "platform"]), (None, ["forge", "platform"])):
            event = "push" if changed is None else "pull_request"
            self.assertEqual(self.chosen(settings, [], event, changed), {"go": expected} if expected else {})
        self.assertEqual(product.select(settings, [], "push", None)["go"][1]["images"], "./a ./b")

    def test_images_or_only_checks(self):
        self.assertEqual(self.chosen({}, ["docker-bake.hcl"], "push", None), {"images": True})
        self.assertEqual(self.chosen({}, ["README.md"], "pull_request", ["README.md"]), {"check": True})

    def test_misspelled_settings_fail(self):
        for settings in ({"ship": []}, {"image": {"nam": "a"}}, {"go": [{"image": "a"}]}, {"data": [{"name": "a"}]}):
            with self.subTest(settings), self.assertRaises(ValueError):
                product.select(settings, [], "push", None)


if __name__ == "__main__":
    unittest.main()
