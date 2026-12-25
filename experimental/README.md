# Experimental Prototypes

This directory holds early-stage prototypes that are **not** part of the GA Basalt Product Suite surface yet. They are kept here to preserve design exploration without cluttering GA CLIs, release bundles, or documentation.

## Contents

- `cmd/basalt-gui-agent`: Linux X11 GUI automation guest agent prototype.
- `cmd/basalt-guest-windows`: Windows guest execution agent prototype (`GOOS=windows GOARCH=amd64`).
- `templates/android`: Android mobile sandbox template prototype.
- `templates/windows`: Windows desktop VM template prototype.

Internal driver scaffolding (`internal/driver/desktopvm`, `internal/driver/android`, `internal/rpc/gui.go`) and optional SDK helpers (`basalt.gui` / `sdk/typescript/src/gui.ts`) remain compiled and unit-tested internally, and will be promoted to GA once end-to-end Worker scheduling, CLI, packaging, and real-host acceptance gates are complete.
