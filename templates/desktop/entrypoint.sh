#!/bin/sh
set -eu
export DISPLAY=:99
Xvfb :99 -screen 0 1280x800x24 &
fluxbox &
x11vnc -display :99 -localhost -nopw -forever -shared &
# Bind noVNC strictly to loopback; access requires basalt authenticated preview.
exec websockify --web=/usr/share/novnc 127.0.0.1:6080 127.0.0.1:5900
