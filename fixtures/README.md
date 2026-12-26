Recorded inputs of `cictl plan`. They describe the push of `sphr2k/platform` `6eb8b09` right before it released `platform/v0.13.0`.

```sh
go run ./cmd/cictl plan --repo ../platform --event-file fixtures/push.json --inventory fixtures/releases.json
```

To record a new push, take its commit from `git log`, run `cictl inventory` before the push releases something, or remove that release and its tag from the output:

```sh
GH_TOKEN=$(gh auth token) GITHUB_REPOSITORY=sphr2k/platform go run ./cmd/cictl inventory > fixtures/releases.json
```
