#!/bin/sh
# Run the go-ci pipeline (build + test + image, no push) using the
# `basalt:latest` Docker image — basalt-in-Docker.
#
# Usage (from anywhere):
#   sh /Users/hejw/basalt/examples/go-ci/docker-run.sh
#
# Requires: dockerd running, `basalt:latest` built (see ../../Dockerfile),
# and golang:alpine + kaniko images already pulled into /var/lib/basalt.
set -e

REPO=/Users/hejw/basalt
DOCKER=${DOCKER:-/opt/docker/docker}

# Strip the push stage (needs registry creds) into a temp pipeline under the
# repo, so it is visible inside the container via the /work bind mount.
NP="$REPO/examples/go-ci/.np.yaml"
sed '/- name: push/,$d' "$REPO/examples/go-ci/pipeline.yaml" > "$NP"
trap 'rm -f "$NP"' EXIT

sudo "$DOCKER" run --rm --privileged \
  -v /var/lib/basalt:/var/lib/basalt \
  -v "$REPO":/work -w /work \
  basalt:latest pipeline run examples/go-ci/.np.yaml
