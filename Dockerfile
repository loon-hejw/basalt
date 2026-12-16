# Runtime image for basalt. The binary is built statically on the host
# (CGO_ENABLED=0) and copied in, so this image just needs a minimal base plus
# iptables — basalt shells out to iptables for container/pipeline bridge
# NAT. util-linux provides nsenter (used by `basalt exec`).
#
# Build:
#   CGO_ENABLED=0 GOOS=linux go build -o basalt .
#   docker build -t basalt:latest .
#
# Run a nested basalt (needs --privileged so cgroup2 is mounted):
#   docker run --rm --privileged basalt:latest run --image alpine:3.24.4 -- echo hi
FROM alpine:3.24.4

RUN apk add --no-cache iptables util-linux && \
    echo root:200000:655360 >> /etc/subuid && \
    echo root:200000:655360 >> /etc/subgid

COPY basalt /usr/local/bin/basalt
COPY LICENSE /usr/share/licenses/basalt/LICENSE

ENTRYPOINT ["/usr/local/bin/basalt"]
