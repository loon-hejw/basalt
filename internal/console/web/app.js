(() => {
  const state = {
    meta: null,
    token: sessionStorage.getItem("basalt_token") || "",
    sandboxes: [],
    nodes: [],
    usage: [],
    selectedId: null,
    view: "overview",
  };

  const $ = (id) => document.getElementById(id);
  const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

  function showToast(msg, kind = "ok") {
    const el = $("toast");
    el.textContent = msg;
    el.className = "toast " + kind;
    clearTimeout(showToast._t);
    showToast._t = setTimeout(() => el.classList.add("hidden"), 4500);
  }

  async function api(method, path, body, extraHeaders = {}) {
    const headers = { Accept: "application/json", ...extraHeaders };
    if (state.token) headers["Authorization"] = "Bearer " + state.token;
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const res = await fetch(path, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
    if (res.status === 204) return null;
    const text = await res.text();
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch { data = { raw: text }; }
    if (!res.ok) {
      throw new Error((data && data.error) || `HTTP ${res.status}`);
    }
    return data;
  }

  function uuidKey() {
    return (crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + Math.random().toString(16).slice(2));
  }

  function setView(name) {
    state.view = name;
    document.querySelectorAll(".nav-item").forEach((b) => b.classList.toggle("active", b.dataset.view === name));
    document.querySelectorAll(".view").forEach((v) => v.classList.add("hidden"));
    $("view-" + name).classList.remove("hidden");
    const titles = {
      overview: ["Overview", "AI Agent Sandbox control plane"],
      sandboxes: ["Sandboxes", "Inspect, run commands, edit files, checkpoint & fork"],
      rollouts: ["Rollouts", "Cross-node RL rollout batch control"],
      nodes: ["Nodes & Usage", "Compute nodes and tenant resource metering"],
      connect: ["Connect (SDK / MCP)", "Drop-in client configuration for this instance"],
    };
    $("view-title").textContent = titles[name][0];
    $("view-subtitle").textContent = titles[name][1];
  }

  function badgeHTML(st) {
    const s = String(st || "unknown").toLowerCase();
    return `<span class="badge ${esc(s)}">${esc(st || "unknown")}</span>`;
  }

  function renderOverview() {
    let running = 0, paused = 0, stopped = 0;
    for (const s of state.sandboxes) {
      if (s.state === "running") running++;
      else if (s.state === "paused") paused++;
      else stopped++;
    }
    $("stat-running").textContent = running;
    $("stat-paused").textContent = paused;
    $("stat-stopped").textContent = stopped;
    $("stat-nodes").textContent = state.nodes.length;

    if (!state.sandboxes.length) {
      $("overview-table-wrap").innerHTML = `<div class="empty-state muted">No sandboxes yet. Click "+ New Sandbox" to launch one.</div>`;
      return;
    }
    const rows = state.sandboxes.slice(0, 12).map((s) => {
      const drv = (s.spec && s.spec.driver) || s.driver || state.meta?.driver || "-";
      const img = (s.spec && s.spec.image) || "-";
      return `<tr class="clickable" data-open="${esc(s.id)}">
        <td class="mono">${esc(s.id)}</td>
        <td>${badgeHTML(s.state)}</td>
        <td class="mono">${esc(drv)}</td>
        <td class="mono">${esc(img)}</td>
        <td class="mono muted">${esc(s.node_id || "local")}</td>
      </tr>`;
    }).join("");
    $("overview-table-wrap").innerHTML = `<table><thead><tr><th>ID</th><th>State</th><th>Driver</th><th>Image</th><th>Node</th></tr></thead><tbody>${rows}</tbody></table>`;
    $("overview-table-wrap").querySelectorAll("tr[data-open]").forEach((tr) => {
      tr.addEventListener("click", () => {
        state.selectedId = tr.dataset.open;
        setView("sandboxes");
        renderSandboxes();
      });
    });
  }

  function renderSandboxes() {
    const q = ($("sb-filter").value || "").trim().toLowerCase();
    const list = state.sandboxes.filter((s) => {
      if (!q) return true;
      const hay = `${s.id} ${s.state} ${s.spec?.driver || ""} ${s.spec?.image || ""}`.toLowerCase();
      return hay.includes(q);
    });
    $("sb-list").innerHTML = list.length ? list.map((s) => `
      <div class="sb-item ${s.id === state.selectedId ? "selected" : ""}" data-id="${esc(s.id)}">
        <div class="sb-item-top">
          <span class="mono small">${esc(s.id)}</span>
          ${badgeHTML(s.state)}
        </div>
        <div class="muted small mono">${esc((s.spec && s.spec.driver) || s.driver || state.meta?.driver || "default")} · ${esc((s.spec && s.spec.image) || "bundle")}</div>
      </div>`).join("") : `<div class="empty-state muted small">No matching sandboxes.</div>`;

    $("sb-list").querySelectorAll(".sb-item").forEach((el) => {
      el.addEventListener("click", () => {
        state.selectedId = el.dataset.id;
        renderSandboxes();
      });
    });

    const cur = state.sandboxes.find((s) => s.id === state.selectedId);
    if (!cur) {
      $("sb-empty").classList.remove("hidden");
      $("sb-detail").classList.add("hidden");
      return;
    }
    $("sb-empty").classList.add("hidden");
    $("sb-detail").classList.remove("hidden");
    $("detail-id").textContent = cur.id;
    $("detail-meta").textContent = `state=${cur.state} · driver=${cur.spec?.driver || cur.driver || state.meta?.driver || "-"} · image=${cur.spec?.image || "bundle"} · node=${cur.node_id || "local"}`;
    loadCheckpoints();
  }

  function renderNodesAndUsage() {
    $("nodes-table-wrap").innerHTML = state.nodes.length
      ? `<table><thead><tr><th>Node ID</th><th>Arch</th><th>Drivers</th><th>Last Seen</th></tr></thead><tbody>${state.nodes.map((n) => `<tr><td class="mono">${esc(n.id)}</td><td class="mono">${esc(n.arch || "-")}</td><td class="mono">${esc((n.drivers || []).join(", ") || "-")}</td><td class="mono muted">${esc(n.last_seen || "-")}</td></tr>`).join("")}</tbody></table>`
      : `<div class="empty-state muted small">No nodes visible (requires nodes permission in cluster mode).</div>`;

    $("usage-table-wrap").innerHTML = state.usage.length
      ? `<table><thead><tr><th>Sandbox</th><th>Driver</th><th>vCPU·s</th><th>Mem MiB·s</th><th>Disk GiB·h</th></tr></thead><tbody>${state.usage.map((u) => `<tr><td class="mono">${esc(u.sandbox_id)}</td><td class="mono">${esc(u.driver)}</td><td class="mono">${esc(u.vcpu_seconds)}</td><td class="mono">${esc(u.mem_mib_seconds)}</td><td class="mono">${esc(u.disk_gib_hours)}</td></tr>`).join("")}</tbody></table>`
      : `<div class="empty-state muted small">No metered usage records in this window.</div>`;
  }

  function renderSnippets() {
    const origin = window.location.origin;
    const isLocal = state.meta && state.meta.mode === "local";
    const sock = state.meta?.socket || "/tmp/basalt-local.sock";
    $("snippet-py").textContent = isLocal
      ? `from basalt import Client\n\nclient = Client("${origin}")  # or Client.local("${sock}")\nsb = client.create({"kind": "session"})\nres = client.run_code(sb["id"], "print(6 * 7)")\nprint(res["stdout"])\nclient.remove(sb["id"])`
      : `import os\nfrom basalt import Client\n\nclient = Client("${origin}", os.environ["BASALT_TOKEN"])\nsb = client.create({"driver": "microvm", "kind": "session"})\nclient.wait(sb["id"])\nprint(client.run_code(sb["id"], "print(6 * 7)")["stdout"])`;

    $("snippet-ts").textContent = isLocal
      ? `import { Client } from "basalt";\n\nconst client = new Client("${origin}"); // or Client.local({ socketPath: "${sock}" })\nconst sb = await client.create({ kind: "session" });\nconst res = await client.runCode(sb.id, "print(6 * 7)");\nconsole.log(res.stdout);`
      : `import { Client } from "basalt";\n\nconst client = new Client("${origin}", process.env.BASALT_TOKEN!);\nconst sb = await client.create({ driver: "microvm", kind: "session" });\nawait client.wait(sb.id);\nconsole.log((await client.runCode(sb.id, "print(6 * 7)")).stdout);`;

    $("snippet-mcp").textContent = JSON.stringify({
      mcpServers: {
        basalt: isLocal
          ? { command: "basalt-sandbox", args: ["mcp", "<SANDBOX_ID>"] }
          : { url: `${origin}/v1/sandboxes/<SANDBOX_ID>/mcp`, headers: { Authorization: "Bearer <BASALT_TOKEN>" } },
      },
    }, null, 2);
  }

  async function refreshAll() {
    try {
      const list = await api("GET", "/v1/sandboxes");
      state.sandboxes = Array.isArray(list) ? list : [];
    } catch (e) {
      showToast("Failed to load sandboxes: " + e.message, "err");
    }
    try {
      const nodes = await api("GET", "/v1/nodes");
      state.nodes = Array.isArray(nodes) ? nodes : [];
    } catch { state.nodes = []; }
    try {
      const usage = await api("GET", "/v1/usage");
      state.usage = Array.isArray(usage?.items) ? usage.items : [];
    } catch { state.usage = []; }
    renderOverview();
    renderSandboxes();
    renderNodesAndUsage();
    renderSnippets();
  }

  async function loadCheckpoints() {
    if (!state.selectedId) return;
    try {
      const cps = await api("GET", `/v1/sandboxes/${state.selectedId}/checkpoints`);
      if (!Array.isArray(cps) || !cps.length) {
        $("cp-list").innerHTML = `<div class="muted small">No checkpoints recorded for this sandbox.</div>`;
        return;
      }
      $("cp-list").innerHTML = cps.map((c) => `
        <div class="cp-row">
          <div>
            <div class="mono small">${esc(c.id)} ${c.name ? `· ${esc(c.name)}` : ""}</div>
            <div class="muted small">${esc(c.created_at || "")}</div>
          </div>
          <button class="btn btn-ghost small" data-rewind="${esc(c.id)}">Rewind</button>
        </div>`).join("");
      $("cp-list").querySelectorAll("[data-rewind]").forEach((btn) => {
        btn.addEventListener("click", async () => {
          try {
            await api("POST", `/v1/sandboxes/${state.selectedId}/rewind`, { checkpoint_id: btn.dataset.rewind });
            showToast("Rewound to checkpoint " + btn.dataset.rewind);
            refreshAll();
          } catch (e) { showToast(e.message, "err"); }
        });
      });
    } catch {
      $("cp-list").innerHTML = `<div class="muted small">Checkpoints are available on cluster microVM sandboxes.</div>`;
    }
  }

  function wireEvents() {
    document.querySelectorAll(".nav-item").forEach((b) => b.addEventListener("click", () => setView(b.dataset.view)));
    document.querySelectorAll(".tab").forEach((t) => {
      t.addEventListener("click", () => {
        document.querySelectorAll(".tab").forEach((x) => x.classList.remove("active"));
        document.querySelectorAll(".tab-panel").forEach((p) => p.classList.add("hidden"));
        t.classList.add("active");
        $("tab-" + t.dataset.tab).classList.remove("hidden");
      });
    });

    $("btn-refresh").addEventListener("click", refreshAll);
    $("sb-filter").addEventListener("input", renderSandboxes);
    $("btn-open-create").addEventListener("click", () => $("create-modal").classList.remove("hidden"));
    $("btn-close-create").addEventListener("click", () => $("create-modal").classList.add("hidden"));
    $("btn-cancel-create").addEventListener("click", () => $("create-modal").classList.add("hidden"));

    $("create-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      const spec = { kind: "session", network: $("c-network").value };
      if ($("c-driver").value) spec.driver = $("c-driver").value;
      if ($("c-image").value.trim()) spec.image = $("c-image").value.trim();
      if ($("c-storage").value.trim()) spec.storage = $("c-storage").value.trim();
      if ($("c-workspace").value.trim()) spec.workspace_id = $("c-workspace").value.trim();
      if ($("c-memory").value) spec.memory_mib = parseInt($("c-memory").value, 10);
      try {
        const created = await api("POST", "/v1/sandboxes", spec, { "Idempotency-Key": uuidKey() });
        $("create-modal").classList.add("hidden");
        state.selectedId = created.id;
        showToast("Sandbox created: " + created.id);
        await refreshAll();
        setView("sandboxes");
      } catch (err) { showToast(err.message, "err"); }
    });

    document.querySelectorAll("[data-action]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        if (!state.selectedId) return;
        const act = btn.dataset.action;
        try {
          if (act === "remove") {
            await api("DELETE", `/v1/sandboxes/${state.selectedId}`);
            showToast("Deleted " + state.selectedId);
            state.selectedId = null;
          } else {
            await api("POST", `/v1/sandboxes/${state.selectedId}/${act}`, act === "resume" ? { allow_disk_fallback: false } : undefined);
            showToast(`Action '${act}' sent to ${state.selectedId}`);
          }
          await refreshAll();
        } catch (err) { showToast(err.message, "err"); }
      });
    });

    $("exec-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      if (!state.selectedId) return;
      const cmd = $("exec-cmd").value.trim();
      if (!cmd) return;
      $("exec-out").textContent = "Running…";
      try {
        const res = await api("POST", `/v1/sandboxes/${state.selectedId}/call`, { op: "exec", args: ["/bin/sh", "-c", cmd], timeout_seconds: 60 });
        $("exec-out").textContent = `[exit ${res.exit_code}]\n${res.stdout || ""}${res.stderr ? "\n--- stderr ---\n" + res.stderr : ""}`;
      } catch (err) { $("exec-out").textContent = "Error: " + err.message; }
    });

    $("btn-list-tree").addEventListener("click", async () => {
      if (!state.selectedId) return;
      try {
        const res = await api("POST", `/v1/sandboxes/${state.selectedId}/call`, { op: "workspace_tree", path: $("file-path").value.trim() || "." });
        const page = JSON.parse(atob(res.data || ""));
        const entries = page.entries || [];
        $("file-tree").innerHTML = entries.length
          ? entries.map((e) => `<button type="button" class="file-chip" data-f="${esc(e.name)}" data-k="${esc(e.kind)}">${e.kind === "dir" ? "📁 " : ""}${esc(e.name)}</button>`).join("")
          : `<span class="muted small">Empty directory</span>`;
        $("file-tree").querySelectorAll(".file-chip").forEach((chip) => {
          chip.addEventListener("click", () => {
            const base = $("file-path").value.trim().replace(/\/+$/, "");
            const next = (base && base !== ".") ? `${base}/${chip.dataset.f}` : chip.dataset.f;
            $("file-path").value = next;
            if (chip.dataset.k === "dir") $("btn-list-tree").click();
            else $("btn-read-file").click();
          });
        });
      } catch (err) { showToast(err.message, "err"); }
    });

    $("btn-read-file").addEventListener("click", async () => {
      if (!state.selectedId) return;
      try {
        const res = await api("POST", `/v1/sandboxes/${state.selectedId}/call`, { op: "read", path: $("file-path").value.trim() });
        $("file-editor").value = new TextDecoder().decode(Uint8Array.from(atob(res.data || ""), (c) => c.charCodeAt(0)));
      } catch (err) { showToast(err.message, "err"); }
    });

    $("btn-save-file").addEventListener("click", async () => {
      if (!state.selectedId) return;
      try {
        const bytes = new TextEncoder().encode($("file-editor").value);
        let bin = "";
        bytes.forEach((b) => { bin += String.fromCharCode(b); });
        await api("POST", `/v1/sandboxes/${state.selectedId}/call`, { op: "write", path: $("file-path").value.trim(), data: btoa(bin) });
        showToast("Saved " + $("file-path").value.trim());
      } catch (err) { showToast(err.message, "err"); }
    });

    $("btn-create-cp").addEventListener("click", async () => {
      if (!state.selectedId) return;
      try {
        const name = $("cp-name").value.trim();
        await api("POST", `/v1/sandboxes/${state.selectedId}/checkpoints`, name ? { name } : undefined);
        $("cp-name").value = "";
        showToast("Checkpoint created");
        loadCheckpoints();
      } catch (err) { showToast(err.message, "err"); }
    });

    $("btn-fork-sb").addEventListener("click", async () => {
      if (!state.selectedId) return;
      try {
        const res = await api("POST", `/v1/sandboxes/${state.selectedId}/fork`, { count: 1 }, { "Idempotency-Key": uuidKey() });
        showToast("Forked children: " + (res.children || []).join(", "));
        refreshAll();
      } catch (err) { showToast(err.message, "err"); }
    });

    $("btn-open-preview").addEventListener("click", async () => {
      if (!state.selectedId) return;
      const port = parseInt($("preview-port").value, 10);
      try {
        const res = await api("POST", `/v1/sandboxes/${state.selectedId}/preview/${port}`);
        $("preview-out").textContent = JSON.stringify(res, null, 2);
      } catch (err) { $("preview-out").textContent = "Error: " + err.message; }
    });

    $("btn-rollout-load").addEventListener("click", async () => {
      const id = $("rollout-id").value.trim();
      if (!id) return;
      try { $("rollout-out").textContent = JSON.stringify(await api("GET", `/v1/rollouts/${id}`), null, 2); }
      catch (err) { $("rollout-out").textContent = "Error: " + err.message; }
    });
    $("btn-rollout-exec").addEventListener("click", async () => {
      const id = $("rollout-id").value.trim(), cmd = $("rollout-cmd").value.trim();
      if (!id || !cmd) return;
      $("rollout-out").textContent = "Executing across rollout batch…";
      try { $("rollout-out").textContent = JSON.stringify(await api("POST", `/v1/rollouts/${id}/exec`, { args: ["/bin/sh", "-c", cmd], timeout_seconds: 120 }), null, 2); }
      catch (err) { $("rollout-out").textContent = "Error: " + err.message; }
    });
    $("btn-rollout-destroy").addEventListener("click", async () => {
      const id = $("rollout-id").value.trim();
      if (!id) return;
      try { await api("DELETE", `/v1/rollouts/${id}`); $("rollout-out").textContent = "Rollout batch destroyed."; showToast("Destroyed rollout " + id); }
      catch (err) { $("rollout-out").textContent = "Error: " + err.message; }
    });

    document.querySelectorAll(".copy-btn").forEach((btn) => {
      btn.addEventListener("click", async () => {
        await navigator.clipboard.writeText($(btn.dataset.copy).textContent);
        showToast("Copied to clipboard");
      });
    });

    $("btn-logout").addEventListener("click", () => {
      sessionStorage.removeItem("basalt_token");
      state.token = "";
      location.reload();
    });

    $("auth-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      state.token = $("auth-token").value.trim();
      try {
        await api("GET", "/v1/sandboxes");
        sessionStorage.setItem("basalt_token", state.token);
        $("auth-gate").classList.add("hidden");
        $("app").classList.remove("hidden");
        $("btn-logout").classList.remove("hidden");
        refreshAll();
      } catch (err) {
        state.token = "";
        $("auth-error").textContent = "Authentication failed: " + err.message;
        $("auth-error").classList.remove("hidden");
      }
    });
  }

  async function boot() {
    wireEvents();
    try {
      state.meta = await api("GET", "/v1/meta");
    } catch {
      state.meta = { mode: "cluster", version: "0.2.0", auth_required: true };
    }
    $("mode-pill").textContent = state.meta.mode === "local" ? `local · ${state.meta.driver || "auto"}` : "cluster mode";
    $("meta-version").textContent = "v" + (state.meta.version || "0.2.0");

    if (state.meta.auth_required && !state.token) {
      $("auth-gate").classList.remove("hidden");
      return;
    }
    if (state.meta.auth_required) $("btn-logout").classList.remove("hidden");
    $("app").classList.remove("hidden");
    await refreshAll();
  }

  boot();
})();
