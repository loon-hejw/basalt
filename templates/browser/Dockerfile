FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    chromium \
    ca-certificates \
    xvfb \
    fluxbox \
    x11vnc \
    novnc \
    websockify \
    fonts-noto-cjk \
    fonts-liberation \
  && rm -rf /var/lib/apt/lists/* \
  && mkdir -p /var/lib/basalt-browser/profile \
  && chmod 0777 /var/lib/basalt-browser /var/lib/basalt-browser/profile
WORKDIR /workspace
COPY entrypoint.sh /usr/local/bin/browser-entrypoint.sh
RUN chmod 0755 /usr/local/bin/browser-entrypoint.sh
CMD ["/usr/local/bin/browser-entrypoint.sh"]
