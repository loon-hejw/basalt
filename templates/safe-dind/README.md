# Safe DinD Template (Nested Containers Inside MicroVM)

Runs static Linux `basalt` inside a hardware-isolated Firecracker KVM or Apple Silicon `Go vz` MicroVM so coding agents can spin up isolated PostgreSQL, Redis, or MinIO test stacks via `basalt run` / `basalt pipeline run` with **zero host socket exposure**.
