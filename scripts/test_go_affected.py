import tempfile
import unittest
from pathlib import Path

from go_affected import image_matrix, output, select


class Selection(unittest.TestCase):
    def test_image_matrix(self):
        products = [
            {"name": "cli", "target": "./cmd/cli"},
            {"name": "agent", "target": "./cmd/agent", "kind": "image"},
            {"name": "operator", "target": "./cmd/operator", "kind": "image",
             "platforms": ["linux/arm64"]},
        ]
        levels = {"cli": 2, "agent": 1, "operator": 2}
        self.assertEqual(image_matrix(products, levels),
                         [{"name": "operator", "target": "./cmd/operator"}])
        levels["operator"] = 0
        self.assertEqual(image_matrix(products, levels), [])
        with self.assertRaisesRegex(ValueError, "duplicate"):
            image_matrix(products + products, levels)

    def test_graph(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            def git(*args):
                return output(root, "git", *args).strip()

            def change(path, data):
                file = root / path
                file.parent.mkdir(parents=True, exist_ok=True)
                if data is None:
                    file.unlink()
                else:
                    file.write_text(data)
                git("add", "-A")
                git("-c", "user.name=test", "-c", "user.email=test@example.com",
                    "commit", "-qm", "fixture")

            git("init", "-q")
            change("m/go.mod", "module example.org/m\n\ngo 1.22\n")
            change("m/shared/lib.go", "package shared\n")
            change("m/a/msg", "before")
            main = 'package main\nimport _ "example.org/m/shared"\n'
            change("m/a/main.go", main + 'import _ "embed"\n//go:embed msg\nvar msg string\nfunc main(){}')
            change("m/b/main.go", main + "func main(){}")
            products = [dict(name=n, target="./"+n) for n in ("a", "b")]
            for path, data, expected in [
                ("m/api/types.go", "package api", (1, 1)),
                ("m/api/types_test.go", "package api", (1, 1)),
                ("m/api/types_test.go", None, (1, 1)),
                ("m/api/types.go", None, (1, 1)),
                ("m/README.md", "docs", (0, 0)),
                ("forge/main.go", "package main", (0, 0)),
                ("m/a/msg", "after", (2, 0)),
                ("m/shared/lib.go", "package shared\nconst X=1", (2, 2)),
                ("m/shared/lib_test.go", "package shared", (1, 1)),
                ("m/a/main.go", main + "func main(){}", (2, 0)),
                ("m/b/main.go", "package main\nfunc main(){}", (0, 2)),
                ("m/shared/lib.go", "package shared", (2, 0)),
            ]:
                change(path, data)
                result = select(root, "m", products, git("rev-parse", "HEAD^"), "push")
                self.assertEqual(tuple(result.values()), expected, path)
