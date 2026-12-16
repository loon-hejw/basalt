# Code Interpreter Template

Stateful Python 3.12 code interpreter template designed for `basalt`:

- Runs `/usr/local/bin/basalt-code-kernel` as a managed `internal/procman` background process (preserving globals, imports, and open descriptors across calls).
- Supports Phase 5.1 `snapshot_memory: true` and `checkpoint`/`rewind` for millisecond restore with preloaded Python state.
- Network defaults to `none` (zero outbound access).

```bash
basalt sandbox up templates/code-interpreter/Sandboxfile
```
