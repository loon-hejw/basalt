# go-ci example

A complete CI pipeline for a Go app, run entirely by basalt: **build → test →
container image build** as ordered stages sharing one workspace. The image stage
uses [kaniko](https://github.com/GoogleContainerTools/kaniko) to build an OCI
image with no Docker daemon.

This example exercises the M9 runtime/pipeline features:

- **image ENV/PATH** — the `build`/`test` stages call `go` directly (no full
  path); the image stage's `ls` works too, because basalt now applies the
  image's configured `PATH`.
- **/dev nodes** — `go build` needs `/dev/null`; basalt now creates the
  standard device nodes in every container.
- **Network** — the build runs offline after the toolchain images are pulled. A public registry push uses the workload's filtered HTTP(S) proxy with `--network egress`.
- **per-stage shell** — kaniko's image has no `/bin/sh`, so the `image` stage
  sets `shell: /busybox/sh` (busybox shipped in kaniko's `:debug` image).

## Files

| File | Purpose |
|------|---------|
| `app/` | the Go module (`main.go`, `main_test.go`, `go.mod`) — no external deps |
| `Dockerfile` | `FROM scratch` + the static binary; minimal final image |
| `pipeline.yaml` | build, test, image and optional registry push |

## Run (build only, no registry needed)

```sh
# In the Lima VM, from the repo root. Pull the toolchain + kaniko images first
# (add HTTPS_PROXY=... before the command if your registry access needs a proxy):
sudo basalt pull golang:alpine
sudo basalt pull gcr.io/kaniko-project/executor:debug

sudo basalt pipeline run examples/go-ci/pipeline.yaml
```

The workspace is seeded from the `context:` directory (`examples/go-ci/` — this
directory), so `app/` and `Dockerfile` are copied into the workspace before any
stage runs. To use a different source directory, pass `--context <dir>` on the
command line:

```sh
sudo basalt pipeline run examples/go-ci/pipeline.yaml --context /path/to/src
```

Add `--keep-workspace` to retain `app-bin` and `image.tar` under the run's `workspace/` directory.

The image stage writes `/workspace/image.tar`. With no registry credentials in the example context, the last stage prints `Skipping registry push`.

## Push to a public registry

1. Copy the example context into a private working directory. Place a registry-scoped Docker credential file at `.docker/config.json` in that copy. For Docker Hub, use the `auths` key `https://index.docker.io/v1/`. For another registry, use its host name, such as `registry.example.com`. Run this context only with a worker trusted with the credential.
2. In a private copy of the pipeline file, change the push stage's `--destination` to your image name. Use the destination's registry name in the Docker config. Remove the example's `--skip-tls-verify` when the registry uses a trusted TLS certificate.
3. Run the pipeline with filtered outbound HTTP(S) enabled.

   ```sh
   sudo basalt pipeline run --network egress --context /path/to/private-context /path/to/pipeline.yaml
   ```
