#!/bin/sh
set -eu
export DISPLAY=:99
Xvfb :99 -screen 0 1280x800x24 -nolisten tcp &
sleep 0.3
fluxbox &
x11vnc -display :99 -localhost -nopw -forever -shared &
if command -v basalt-gui-agent >/dev/null 2>&1; then
  basalt-gui-agent --listen 127.0.0.1:8088 --display :99 &
fi
# Bind noVNC strictly to loopback; access requires basalt authenticated preview.
exec websockify --web=/usr/share/novnc 127.0.0.1:6080 127.0.0.1:5900
