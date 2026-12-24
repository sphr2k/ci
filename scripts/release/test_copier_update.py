"""Run the template update of a consumer against a stand-in for Copier."""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "renovate"))
import copier_update  # noqa: E402

OLD, NEW = "a" * 40, "b" * 40
# Called as `copier --answers-file FILE --vcs-ref REF`.
MERGES = """
import pathlib, sys
assert sys.argv[4] == "%s"
pathlib.Path("new.yml").open("a").write(sys.argv[2] + "\\n")
""" % NEW
CONFLICTS = """
import subprocess
blob = subprocess.check_output(["git", "hash-object", "-w", "ci.yml"], text=True).strip()
subprocess.run(["git", "rm", "-q", "--cached", "ci.yml"], check=True)
subprocess.run(["git", "update-index", "--index-info"], check=True, text=True,
               input="".join(f"100644 {blob} {stage}\\tci.yml\\n" for stage in (1, 2, 3)))
open("ci.yml", "w").write("<<<<<<<")
open("new.yml", "w").write("left over")
"""


class CopierUpdate(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.addCleanup(os.chdir, os.getcwd())
        os.chdir(work.name)
        copier_update.git("init", "--quiet")
        for name in (".copier-answers.a.yml", ".copier-answers.b.yml"):
            Path(name).write_text(f"ci_ref: {OLD}\n")
        Path("ci.yml").write_text(f"uses: {OLD}\n")
        self.base = copier_update.commit()
        # Renovate has changed the pins and committed nothing.
        for name in (".copier-answers.a.yml", ".copier-answers.b.yml", "ci.yml"):
            Path(name).write_text(Path(name).read_text().replace(OLD, NEW))

    def run_with(self, script):
        result = copier_update.main((sys.executable, "-c", script))
        self.assertEqual(copier_update.git("rev-parse", "HEAD").strip(), self.base)
        self.assertEqual(Path("ci.yml").read_text(), f"uses: {NEW}\n")
        return result, set(copier_update.git("status", "--porcelain").split("\n")) - {""}

    pins = {" M .copier-answers.a.yml", " M .copier-answers.b.yml", " M ci.yml"}

    def test_leaves_pins_and_template_changes_for_renovate(self):
        self.assertEqual(self.run_with(MERGES), (0, self.pins | {"?? new.yml"}))
        self.assertEqual(Path("new.yml").read_text(), ".copier-answers.a.yml\n.copier-answers.b.yml\n")

    def test_a_conflict_fails_and_leaves_only_the_pins(self):
        self.assertEqual(self.run_with(CONFLICTS), (1, self.pins))

    def test_a_failing_copier_leaves_only_the_pins(self):
        with self.assertRaises(subprocess.CalledProcessError):
            copier_update.main((sys.executable, "-c", "open('new.yml', 'w'); raise SystemExit(1)"))
        self.assertFalse(Path("new.yml").exists())
        self.assertEqual(copier_update.git("rev-parse", "HEAD").strip(), self.base)


if __name__ == "__main__":
    unittest.main()
