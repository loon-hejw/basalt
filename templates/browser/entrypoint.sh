#!/bin/sh
set -eu
# Bind CDP strictly to loopback; external callers must traverse basalt's authenticated preview gateway.
exec chromium \
  --headless=new \
  --no-sandbox \
  --disable-gpu \
  --disable-dev-shm-usage \
  --remote-debugging-address=127.0.0.1 \
  --remote-debugging-port=9222 \
  about:blank
