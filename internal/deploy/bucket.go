package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/sphr2k/ci/internal/s3"
)

// Bucket is a directory of S3-compatible storage. Every version of the data gets a directory of its own, and current.json
// names the one to read. A reader therefore never sees a mixture.
type Bucket struct {
	Endpoint string `json:"endpoint"`
	Name     string `json:"name"`
	Prefix   string `json:"prefix"`
	// Version is where the data names its version: the field of a JSON file. The same field is in current.json.
	Version struct {
		File  string `json:"file"`
		Field string `json:"field"`
	} `json:"version"`
	// Credentials is the prefix of the variables ACCESS_KEY_ID, SECRET_ACCESS_KEY and SESSION_TOKEN.
	Credentials string `json:"credentials"`
}

var (
	bucketName  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	directory   = regexp.MustCompile(`^(?:[A-Za-z0-9_-]+/)*$`)
	dataVersion = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	objectName  = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(?:/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
)

func (*Bucket) accepts() string { return dataPackage }

func (b *Bucket) deploy(ctx context.Context, e Environment, c component) error {
	if !strings.HasPrefix(b.Endpoint, "https://") || strings.Count(b.Endpoint, "/") != 2 || !bucketName.MatchString(b.Name) || !directory.MatchString(b.Prefix) {
		return errors.New("invalid endpoint, bucket or prefix")
	}
	version, err := b.version(c)
	if err != nil {
		return err
	}
	client := s3.Client{Transport: e.Transport, Wait: []time.Duration{e.Pause, 2 * e.Pause, 4 * e.Pause}, Credentials: aws.Credentials{AccessKeyID: e.Getenv(b.Credentials + "ACCESS_KEY_ID"),
		SecretAccessKey: e.Getenv(b.Credentials + "SECRET_ACCESS_KEY"), SessionToken: e.Getenv(b.Credentials + "SESSION_TOKEN")}}
	if client.Credentials.AccessKeyID == "" || client.Credentials.SecretAccessKey == "" {
		return fmt.Errorf("the credentials %sACCESS_KEY_ID and %[1]sSECRET_ACCESS_KEY are missing", b.Credentials)
	}
	base := b.Endpoint + "/" + b.Name + "/" + b.Prefix
	raw, err := client.Send(ctx, http.MethodGet, base+"current.json", nil, nil)
	if missing, ok := errors.AsType[s3.Error](err); err != nil && (!ok || missing.Status != http.StatusNotFound) {
		return fmt.Errorf("reading current.json: %w", err)
	}
	var current map[string]any
	if json.Unmarshal(raw, &current) == nil && current[b.Version.Field] == version {
		_, _ = fmt.Fprintf(e.Log, "%s: %s is already live\n", c.name, version)
		return nil
	}
	put := func(name string, content []byte) error {
		kind := "application/octet-stream"
		if path.Ext(name) == ".json" {
			kind = "application/json"
		}
		if _, err := client.Send(ctx, http.MethodPut, base+name, map[string]string{"Content-Type": kind}, content); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(c.files)) {
		if !objectName.MatchString(name) {
			return fmt.Errorf("unsupported file name %q", name)
		}
		if err := put(version+"/"+name, c.files[name]); err != nil {
			return err
		}
	}
	pointer, err := json.Marshal(map[string]string{b.Version.Field: version})
	if err != nil {
		return err
	}
	if err := put("current.json", pointer); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(e.Log, "%s: %s is live\n", c.name, version)
	return nil
}

func (b *Bucket) version(c component) (string, error) {
	var document map[string]any
	if err := json.Unmarshal(c.files[b.Version.File], &document); err != nil {
		return "", fmt.Errorf("%s: %w", b.Version.File, err)
	}
	version, _ := document[b.Version.Field].(string)
	if !dataVersion.MatchString(version) {
		return "", fmt.Errorf("%s names no usable version in %s", b.Version.File, b.Version.Field)
	}
	return version, nil
}
