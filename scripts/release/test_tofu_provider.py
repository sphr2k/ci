"""Package a tiny builder's output and check it against the format OpenTofu documents."""
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
import zipfile

import archive_index
import tofu_provider

REVISION = "a" * 40
# Reports the platform it was asked for and the one it runs on itself.
BUILDER = """package main

import (
	"flag"
	"os"
	"path/filepath"
	"runtime"
)

func main() {
	check := flag.Bool("check", false, "")
	version := flag.String("version", "", "")
	output := flag.String("output", "", "")
	flag.Parse()
	if *check {
		os.WriteFile("checked", nil, 0o644)
		return
	}
	os.MkdirAll(filepath.Dir(*output), 0o755)
	text := *version + " " + os.Getenv("GOOS") + "/" + os.Getenv("GOARCH") + " " + os.Getenv("CGO_ENABLED") + " " + runtime.GOOS
	os.WriteFile(*output, []byte(text), 0o755)
}
"""


class TofuProvider(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name)

    def test_builds_packages_and_the_index_opentofu_expects(self):
        module, packages, layout = self.work / "module", self.work / "packages", self.work / "layout"
        module.mkdir()
        (module / "go.mod").write_text("module example.com/builder\n\ngo 1.27\n")
        (module / "main.go").write_text(BUILDER)
        for platform in tofu_provider.PLATFORMS["provider"]:
            tofu_provider.build(module, "demo", "0.1.0", platform, packages)
        self.assertTrue((module / "checked").exists())
        native = tofu_provider.host.system().lower()
        for platform in ("linux/amd64", "linux/arm64", "darwin/arm64"):
            with zipfile.ZipFile(packages / f"terraform-provider-demo_0.1.0_{platform.replace('/', '_')}.zip") as archive:
                self.assertEqual(archive.read("terraform-provider-demo_v0.1.0").decode(), f"0.1.0 {platform} 0 {native}")

        digest = archive_index.assemble(
            tofu_provider.validate(packages, "demo", "0.1.0"), "v0.1.0", REVISION, *tofu_provider.TYPES[:2], layout, tofu_provider.TYPES[2])

        def manifest(reference):
            return json.loads(subprocess.check_output(["oras", "manifest", "fetch", "--oci-layout", f"{layout}@{reference}"]))
        index = manifest(digest)
        self.assertEqual(index["artifactType"], "application/vnd.opentofu.provider")
        self.assertEqual(index["annotations"]["org.opencontainers.image.version"], "v0.1.0")
        self.assertEqual({f"{entry['platform']['os']}/{entry['platform']['architecture']}" for entry in index["manifests"]},
                         {"linux/amd64", "linux/arm64", "darwin/arm64"})
        for entry in index["manifests"]:
            child = manifest(entry["digest"])
            self.assertEqual({entry["artifactType"], child["artifactType"]}, {"application/vnd.opentofu.provider-target"})
            self.assertEqual([layer["mediaType"] for layer in child["layers"]], ["archive/zip"])

    def test_versions_come_from_the_plan(self):
        self.assertEqual(tofu_provider.number("v1.2.3"), "1.2.3")
        self.assertEqual(tofu_provider.number(""), "0.0.1")
        with self.assertRaises(ValueError):
            tofu_provider.number("1.2.3")

    def test_rejects_an_incomplete_package_set(self):
        (self.work / "terraform-provider-demo_0.1.0_linux_amd64.zip").touch()
        with self.assertRaisesRegex(ValueError, "unexpected provider packages"):
            tofu_provider.validate(self.work, "demo", "0.1.0")


if __name__ == "__main__":
    unittest.main()
