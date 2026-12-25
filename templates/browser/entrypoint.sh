#!/bin/sh
set -eu

BROWSER_MODE="${BROWSER_MODE:-headless}"
BROWSER_VIEWPORT="${BROWSER_VIEWPORT:-1280x800x24}"
BROWSER_PROFILE_DIR="${BROWSER_PROFILE_DIR:-/var/lib/basalt-browser/profile}"
CDP_PORT="${CDP_PORT:-9222}"
NOVNC_PORT="${NOVNC_PORT:-6080}"

mkdir -p "$BROWSER_PROFILE_DIR"

COMMON_ARGS="--no-sandbox --disable-dev-shm-usage --remote-debugging-address=127.0.0.1 --remote-debugging-port=${CDP_PORT} --user-data-dir=${BROWSER_PROFILE_DIR} --disable-blink-features=AutomationControlled --no-first-run --no-default-browser-check"

case "$BROWSER_MODE" in
  gui)
    export DISPLAY=:99
    Xvfb :99 -screen 0 "$BROWSER_VIEWPORT" -nolisten tcp &
    sleep 0.3
    fluxbox &
    x11vnc -display :99 -localhost -nopw -forever -shared &
    websockify --web=/usr/share/novnc "127.0.0.1:${NOVNC_PORT}" 127.0.0.1:5900 &
    # shellcheck disable=SC2086
    exec chromium $COMMON_ARGS --use-gl=angle --use-angle=swiftshader --window-size=1280,800 about:blank
    ;;
  headless)
    # shellcheck disable=SC2086
    exec chromium $COMMON_ARGS --headless=new --disable-gpu about:blank
    ;;
  *)
    echo "unsupported BROWSER_MODE: $BROWSER_MODE (expected headless or gui)" >&2
    exit 2
    ;;
esac
