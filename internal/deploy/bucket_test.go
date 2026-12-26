package deploy

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func bucket() *Bucket {
	b := &Bucket{Endpoint: "https://storage.example", Name: "bucket", Prefix: "index/", Credentials: "DATA_"}
	b.Version.File, b.Version.Field = "index.json", "build"
	return b
}

func TestBucket(t *testing.T) {
	w := start(t)
	files := map[string]string{"index.json": `{"build":"b1"}`, "pack.bin": "data"}
	config := Config{Reference: w.release("ghcr.io/o/app/data", dataPackage, files), Bucket: bucket()}
	w.objects["index/current.json"] = []byte(`{"build":"b0"}`)
	if err := w.run(config); err != nil {
		t.Fatal(err)
	}
	// The pointer comes last.
	if want := []string{"index/b1/index.json", "index/b1/pack.bin", "index/current.json"}; !slices.Equal(w.requests, want) {
		t.Errorf("wrote %v, want %v", w.requests, want)
	}
	if string(w.objects["index/b1/pack.bin"]) != "data" || string(w.objects["index/current.json"]) != `{"build":"b1"}` {
		t.Errorf("got %q", w.objects)
	}
	if want := map[string]string{"index/b1/index.json": "application/json", "index/b1/pack.bin": "application/octet-stream", "index/current.json": "application/json"}; !maps.Equal(w.kinds, want) {
		t.Errorf("got %v", w.kinds)
	}
	w.requests = nil
	if err := w.run(config); err != nil || len(w.requests) != 0 {
		t.Errorf("the same version again: wrote %v, %v", w.requests, err)
	}
}

func TestBucketStartsEmpty(t *testing.T) {
	w := start(t)
	reference := w.release("ghcr.io/o/app/data", dataPackage, map[string]string{"index.json": `{"build":"b1"}`})
	if err := w.run(Config{Reference: reference, Bucket: bucket()}); err != nil || len(w.requests) != 2 {
		t.Errorf("wrote %v, %v", w.requests, err)
	}
}

func TestBucketKeepsThePointer(t *testing.T) {
	for name, change := range map[string]func(*world, *Bucket, map[string]string){
		"failed upload": func(w *world, _ *Bucket, _ map[string]string) { w.fail["PUT index/b1/pack.bin"] = http.StatusForbidden },
		"unreadable": func(w *world, _ *Bucket, _ map[string]string) {
			w.fail["GET index/current.json"] = http.StatusForbidden
		},
		"no credentials":    func(w *world, _ *Bucket, _ map[string]string) { w.env["DATA_SECRET_ACCESS_KEY"] = "" },
		"no version":        func(_ *world, _ *Bucket, files map[string]string) { files["index.json"] = `{}` },
		"unusable version":  func(_ *world, _ *Bucket, files map[string]string) { files["index.json"] = `{"build":"../b"}` },
		"no version file":   func(_ *world, _ *Bucket, files map[string]string) { delete(files, "index.json") },
		"unusual file name": func(_ *world, _ *Bucket, files map[string]string) { files["a b"] = "" },
		"plain HTTP":        func(_ *world, b *Bucket, _ map[string]string) { b.Endpoint = "http://storage.example" },
		"path in endpoint":  func(_ *world, b *Bucket, _ map[string]string) { b.Endpoint += "/x" },
		"invalid bucket":    func(_ *world, b *Bucket, _ map[string]string) { b.Name = "a/b" },
		"invalid prefix":    func(_ *world, b *Bucket, _ map[string]string) { b.Prefix = "../" },
	} {
		w, b, files := start(t), bucket(), map[string]string{"index.json": `{"build":"b1"}`, "pack.bin": "data"}
		change(w, b, files)
		err := w.run(Config{Reference: w.release("ghcr.io/o/app/data", dataPackage, files), Bucket: b})
		if err == nil || w.objects["index/current.json"] != nil || strings.Contains(err.Error(), "s3-secret") {
			t.Errorf("%s: got %v and %q", name, err, w.objects["index/current.json"])
		}
	}
}
