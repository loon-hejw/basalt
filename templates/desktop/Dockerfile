FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    xvfb fluxbox x11vnc novnc websockify xdotool scrot xclip ca-certificates \
  && rm -rf /var/lib/apt/lists/*
WORKDIR /workspace
COPY entrypoint.sh /usr/local/bin/desktop-entrypoint.sh
RUN chmod 0755 /usr/local/bin/desktop-entrypoint.sh
CMD ["/usr/local/bin/desktop-entrypoint.sh"]
