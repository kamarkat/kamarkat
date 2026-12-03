# Ephemeral Runs, Git-Worktree Isolation, and Automatic Open-Port Selection

Multiple coding agents or test runners can run independent `kakt emu` environments concurrently—one per git worktree or test branch—with zero Docker containers and zero port or state collisions.

## How isolation works across concurrent instances

Every `kakt emu` instance allocates its own:

- **`envtest` control plane (`kube-apiserver` + `etcd`) and HTTP/HTTPS subsystems** on dynamically assigned free loopback ports (`127.0.0.1:0`).
- **Ephemeral PKI (`ca.crt`, `ca-bundle.crt`), `kubeconfig`, in-memory S3, workspace-sync, OIDC keys, and child workload state directory**.
- **Automatic NodePort fallback:** if two parallel `kakt emu` clusters independently assign the same `NodePort` (e.g., `30000`) to a Kubernetes `Service`, `PodRunner` steps upward (`info port 30000 is already in use. trying 30001 instead`) rather than failing to bind.

## Pattern 1 — Ephemeral single-command isolation (`kakt emu run`)

Best for CI, single-branch PR checks, or an agent validating a change before tearing everything down:

```bash
kakt emu run \
  -c kamarkat-emu.yaml \
  --port APP_PORT=3000 \
  --port BFF_PORT=3001 \
  --strict-census \
  -- pnpm test
```

What happens automatically:
1. Boots a throwaway emulator in a temporary state dir (`kakt-emu-*`).
2. Resolves each requested `--port` / `ports:` entry sequentially without colliding with already-bound ports (or earlier entries in the same run):
   - e.g., if `3000` is occupied, logs `info port 3000 is already in use. trying 3001 instead` to stderr, exports `APP_PORT=3001`, and bumps `BFF_PORT` to `3002`.
3. Exports all emulator endpoints + resolved ports (`APP_PORT`, `BFF_PORT`, etc.) to the child command.
4. Checks `/__emu/census` on exit (`--strict-census` fails if any `EphemeralJob`, `PreviewAccess`, or subprocess leaked) and removes the entire temp state directory on exit.

## Pattern 2 — Parallel warm environments per Git Worktree (`--worktree`)

When multiple agents edit separate git worktrees concurrently (e.g., `git worktree add ../repo-feat-a` and `../repo-feat-b`), never share the `"default"` instance name.

`kakt emu up`, `ensure`, `env`, and `down` handle worktree isolation automatically:

- **Linked git worktrees (`git worktree add`):** when `.git` is a worktree file and `--name` is omitted, `kakt emu` automatically derives a deterministic per-worktree name (`wt-<dir>-<hash8>`) so it never collides with or stops another worktree's emulator.
- **Explicit flag (`--worktree`) or explicit `--name`:** pass `--worktree` in any directory to scope deterministically to that checkout path, or `--name feat-a` for a readable slug.

```bash
# Inside worktree A (automatically gets its own wt-... instance + open ports)
kakt emu up -c ./kamarkat-emu.yaml --port SDK_PORT=3000 --port BFF_PORT=3001 --port FRONTEND_PORT=3002
kakt emu ensure -- pnpm test:e2e
kakt emu down

# Simultaneously inside worktree B (runs concurrently on next free ports, e.g. 3003/3004/3005)
kakt emu up -c ./kamarkat-emu.yaml --port SDK_PORT=3000 --port BFF_PORT=3001 --port FRONTEND_PORT=3002
(
  eval "$(kakt emu env)"
  pnpm dev:agent-test
)
kakt emu down
```

Check all active isolated environments across worktrees at any time:

```bash
kakt emu status      # lists every running instance, PID, endpoints, and resolved ports
kakt emu down --all  # clean shutdown of all background instances
```

## Querying an open port directly (`kakt emu find-port`)

If a test harness starts its own subprocess before/outside `kakt emu`, probe with:

```bash
FREE_PORT=$(kakt emu find-port 3000)
# stderr if busy: info port 3000 is already in use. trying 3001 instead
# stdout: 3001
```

## Testing agent & code changes safely in isolation

When an agent edits agent prompts/code in one git worktree while another instance runs elsewhere:

1. **Point `imageMap` `workdir` to relative paths in the worktree's `kamarkat-emu.yaml`:** `LoadConfig` resolves relative `workdir` paths relative to the `kamarkat-emu.yaml` directory, so each worktree runs its own modified agent code instead of the main repo checkout.
2. **Isolate external shared databases:** If your consumer app connects to PostgreSQL, give each worktree its own database/schema in `DATABASE_URL` so parallel agents do not race on migrations or seeded test rows.
3. **Avoid shared `KAKT_EMU_STATE_DIR` overrides when isolating worktrees:** Leave `KAKT_EMU_STATE_DIR` unset (or set a unique path per worktree) so instances stay isolated under `~/.cache` / `os.UserCacheDir()`.
4. **Prevent host NodePort / localhost hardcoded assumptions:** Read server URLs from `kakt emu env` (`AGENT_GATEWAY_URL`, `KAKT_EMU_URL`, resolved `ports:` env vars) instead of hardcoding `3000`/`3001`/`3002` in tests.
