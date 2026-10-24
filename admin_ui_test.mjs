import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";

const source = readFileSync(new URL("./admin.html", import.meta.url), "utf8");
const script = source.match(/<script>([\s\S]*?)<\/script>/)[1];

function fixture(count = 60) {
  return {
    status: "healthy", uptime: 3661,
    counters: { activeConnections: 1, requestsTotal: 200, cacheHits: 50, backendErrors: 0, inflightRequests: 2, cacheSize: 10 },
    proxy: { cacheEnabled: true, cacheType: "memory", loadBalancingStrategy: "round_robin" },
    admin: { authRequired: true, networkRestricted: true },
    routes: Array.from({ length: count }, (_, i) => ({ id: "svc-" + i, name: "Service " + i, domain: "example.com", path: "/api/" + i, backends: i % 3, protected: i % 2 === 0 })),
    connections: [{ id: "conn-1", nodeId: "home", name: "Home gateway", authentication: "ed25519", protocolVersion: 1, ready: true, selectable: true, inflight: 2, maxInflight: 64, weight: 1, bytesSent: 1024, bytesReceived: 2048 }],
    nodes: [{ id: "home", state: "approved", tags: ["home"] }],
    runtimeScheduler: { "/sched/goroutines:goroutines": 24 },
  };
}

// Exercise the actual inline script without a browser dependency. This adapter
// records DOM writes and delivers control events; it does not model layout.
async function setup(data = fixture(), initialError) {
  const elements = new Map(), timers = new Map(), requests = [], documentEvents = new Map();
  let timerID = 0, nextData = data, nextError = initialError;
  const document = {
    hidden: false,
    activeElement: null,
    getElementById(id) {
      assert.ok(elements.has(id), "unknown element: " + id);
      return elements.get(id);
    },
    addEventListener(type, fn) { documentEvents.set(type, fn); },
    async emit(type) { await documentEvents.get(type)?.(); },
  };
  for (const match of source.matchAll(/<([a-z][\w-]*)\b([^>]*\bid="([^"]+)"[^>]*)>/gi)) {
    const [, tag, attributes, id] = match;
    assert.ok(!elements.has(id), "duplicate id: " + id);
    const events = new Map();
    const tail = source.slice(match.index + match[0].length);
    const initial = tail.slice(0, tail.indexOf("</" + tag + ">"));
    let markup = initial;
    const element = {
      textContent: initial.replace(/<[^>]*>/g, ""),
      value: "", checked: /\bchecked\b/.test(attributes),
      disabled: /\bdisabled\b/.test(attributes), hidden: /\bhidden\b/.test(attributes),
      attributes: new Map(), writes: 0,
      set innerHTML(value) { markup = value; this.writes++; },
      get innerHTML() { return markup; },
      setAttribute(key, value) { this.attributes.set(key, value); },
      addEventListener(type, fn) { events.set(type, fn); },
      focus() { document.activeElement = this; },
      async emit(type, props = {}) {
        if (type === "click" && this.disabled) return;
        const event = { preventDefault() {}, ...props };
        await events.get(type)?.(event);
      },
    };
    elements.set(id, element);
  }
  const sandbox = vm.createContext({
    document, console, Intl, Date, AbortController, TypeError,
    setTimeout(fn, ms) { const id = ++timerID; timers.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timers.delete(id); },
    async fetch(url, options) {
      requests.push({ url, options });
      if (nextError === "timeout") {
        return new Promise((_, reject) => options.signal.addEventListener("abort", () => reject({ name: "AbortError" }), { once: true }));
      }
      if (nextError === "network") throw new TypeError("network failure");
      if (typeof nextError === "number") return { ok: false, status: nextError };
      return { ok: true, json: async () => structuredClone(nextData) };
    },
  });
  vm.runInContext(script + "\nglobalThis.ui = { load, bytes, uptime, escapeHTML };", sandbox);
  const flush = () => new Promise((resolve) => setImmediate(resolve));
  await flush();
  return {
    ui: sandbox.ui, document, requests, timers,
    element: (id) => document.getElementById(id),
    respond(value, error) { nextData = value; nextError = error; },
    async fire(ms) {
      const entry = [...timers].find(([, timer]) => timer.ms === ms);
      assert.ok(entry, "no timer for " + ms + " ms");
      timers.delete(entry[0]);
      await entry[1].fn();
      await flush();
    },
    flush,
  };
}

test("large inventories render only one page and keep page bounds", async () => {
  const env = await setup(fixture(10000));
  assert.equal((env.element("routes").innerHTML.match(/<tr>/g) || []).length, 25);
  assert.equal(env.element("previous").disabled, true);
  assert.equal(env.element("next").disabled, false);
  await env.element("next").emit("click");
  assert.match(env.element("page-info").textContent, /^26–50/);
  env.respond(fixture(3));
  await env.ui.load();
  assert.match(env.element("page-info").textContent, /^1–3/);
  assert.equal(env.element("next").disabled, true);
});

test("search and route filters compose and reset", async () => {
  const env = await setup();
  env.element("search").value = "/api/1";
  await env.element("search").emit("input");
  env.element("route-filter").value = "protected";
  await env.element("route-filter").emit("change");
  assert.match(env.element("routes").innerHTML, /Service 10/);
  assert.doesNotMatch(env.element("routes").innerHTML, /Service 11</);
  env.element("search").value = "not-a-service";
  await env.element("search").emit("input");
  assert.match(env.element("routes").innerHTML, /No matching routes/);
  await env.element("reset-filters").emit("click");
  assert.equal(env.element("search").value, "");
  assert.equal(env.element("route-filter").value, "all");
  assert.equal(env.document.activeElement, env.element("search"));
});

test("tabs support keyboard selection and contextual search", async () => {
  const env = await setup();
  await env.element("routes-tab").emit("keydown", { key: "ArrowRight" });
  assert.equal(env.element("connections-panel").hidden, false);
  assert.equal(env.element("routes-panel").hidden, true);
  assert.equal(env.element("connections-tab").attributes.get("aria-selected"), "true");
  assert.equal(env.document.activeElement, env.element("connections-tab"));
  assert.match(env.element("connections").innerHTML, /1 KiB sent/);
  await env.element("connections-tab").emit("keydown", { key: "End" });
  assert.equal(env.element("nodes-panel").hidden, false);
  assert.match(env.element("nodes").innerHTML, /Approved/);
  env.element("search").value = "HOME";
  await env.element("search").emit("input");
  assert.match(env.element("nodes").innerHTML, /home/);
});

test("each inventory view remembers its search", async () => {
  const env = await setup();
  env.element("search").value = "/api/1";
  await env.element("search").emit("input");
  await env.element("routes-tab").emit("click");
  assert.equal(env.element("search").value, "/api/1");
  await env.element("connections-tab").emit("click");
  assert.equal(env.element("search").value, "");
  env.element("search").value = "home";
  await env.element("search").emit("input");
  await env.element("routes-tab").emit("click");
  assert.equal(env.element("search").value, "/api/1");
  await env.element("connections-tab").emit("click");
  assert.equal(env.element("search").value, "home");
});

test("zero Go timestamps mean no node expiry", async () => {
  const data = fixture();
  data.nodes[0].expiresAt = "0001-01-01T00:00:00Z";
  data.counters.requestsTotal = 123456789;
  const env = await setup(data);
  await env.element("nodes-tab").emit("click");
  assert.match(env.element("nodes").innerHTML, /No expiry/);
  assert.equal(env.element("requests").title, new Intl.NumberFormat().format(123456789));
});

test("failed refresh preserves data and recovery clears the notice", async () => {
  const env = await setup();
  const rows = env.element("routes").innerHTML;
  env.respond(null, 503);
  await env.ui.load();
  assert.equal(env.element("routes").innerHTML, rows);
  assert.equal(env.element("status").textContent, "Stale data");
  assert.equal(env.element("error-notice").hidden, false);
  assert.match(env.element("error-detail").textContent, /HTTP 503/);
  env.respond(fixture());
  await env.ui.load();
  assert.equal(env.element("error-notice").hidden, true);
  assert.equal(env.element("status").textContent, "Connected");
});

test("invalid snapshots leave the complete last successful update intact", async () => {
  const env = await setup();
  const ids = ["routes", "runtime", "config", "requests", "backends", "routes-count", "page-info", "updated"];
  const before = ids.map((id) => [env.element(id).innerHTML, env.element(id).textContent]);
  const invalid = [
    null,
    [],
    { ...fixture(), status: {} },
    { ...fixture(), routes: {} },
    { ...fixture(), routes: [null] },
    { ...fixture(), routes: [{ name: ["invalid"] }] },
    { ...fixture(), counters: { requestsTotal: "200" } },
    { ...fixture(), connections: [{ ready: "yes" }] },
    { ...fixture(), nodes: [{ tags: "home" }] },
    { ...fixture(), proxy: { cacheEnabled: "false" } },
    { ...fixture(), runtimeScheduler: { threads: {} } },
  ];
  for (const data of invalid) {
    if (data?.counters) data.counters.activeConnections = 99;
    env.respond(data);
    await env.ui.load();
    assert.match(env.element("error-detail").textContent, /invalid status response/);
    assert.deepEqual(ids.map((id) => [env.element(id).innerHTML, env.element(id).textContent]), before);
  }
  env.respond(fixture(1));
  await env.ui.load();
  assert.equal(env.element("status").textContent, "Connected");
  assert.equal(env.element("routes-count").textContent, "1");
});

test("empty inventories and absent optional views have explicit empty states", async () => {
  const data = fixture(0);
  delete data.connections;
  data.nodes = null;
  const env = await setup(data);
  assert.match(env.element("routes").innerHTML, /No routes registered/);
  assert.equal(env.element("status").textContent, "Connected");
  await env.element("connections-tab").emit("click");
  assert.match(env.element("connections").innerHTML, /No connected backends/);
  await env.element("nodes-tab").emit("click");
  assert.match(env.element("nodes").innerHTML, /No node identities configured/);
  assert.equal(env.element("next").disabled, true);
});

test("search matches escaped domains and displayed connection labels", async () => {
  const data = fixture(1);
  data.routes[0].domain = "^example\\.com$";
  data.connections[0].authentication = "shared-key";
  data.connections[0].ready = false;
  const env = await setup(data);
  env.element("search").value = "example.com";
  await env.element("search").emit("input");
  assert.match(env.element("routes").innerHTML, /Service 0/);
  const changed = fixture(1);
  changed.routes[0].domain = "^other\\.com$";
  env.respond(changed);
  await env.ui.load();
  assert.match(env.element("routes").innerHTML, /No matching routes/);
  env.respond(data);
  await env.ui.load();
  await env.element("connections-tab").emit("click");
  for (const query of ["shared key", "not ready"]) {
    env.element("search").value = query;
    await env.element("search").emit("input");
    assert.match(env.element("connections").innerHTML, /Home gateway/);
    assert.doesNotMatch(env.element("connections").innerHTML, /No matching/);
  }
});

test("automatic retries back off to one minute and reset after recovery", async () => {
  const env = await setup();
  env.respond(null, 503);
  await env.fire(5000);
  for (const delay of [10000, 20000, 40000, 60000, 60000]) {
    assert.equal(env.timers.size, 1);
    assert.match(env.element("error-detail").textContent, new RegExp("Automatic retry in " + delay / 1000 + "s"));
    await env.fire(delay);
  }
  env.respond(fixture());
  await env.fire(60000);
  assert.equal(env.element("status").textContent, "Connected");
  assert.equal(env.timers.size, 1);
  assert.equal([...env.timers.values()][0].ms, 5000);
});

test("access errors pause polling until the user retries", async () => {
  for (const status of [401, 403]) {
    const env = await setup();
    env.respond(null, status);
    await env.fire(5000);
    assert.equal(env.element("auto-refresh").checked, false);
    assert.equal(env.timers.size, 0);
    assert.match(env.element("error-detail").textContent, /Admin access was denied/);
    assert.doesNotMatch(env.element("error-detail").textContent, /Automatic retry/);
    env.respond(fixture());
    await env.element("refresh").emit("click");
    assert.equal(env.element("error-notice").hidden, true);
    assert.equal(env.element("status").textContent, "Paused");
    assert.equal(env.timers.size, 0);
  }
});

test("unrecognized load balancing strategies remain readable", async () => {
  const data = fixture();
  data.proxy.loadBalancingStrategy = "__proto__";
  const env = await setup(data);
  assert.match(env.element("config").innerHTML, />__proto__</);
  assert.doesNotMatch(env.element("config").innerHTML, /\[object Object\]/);
});

test("initial failure does not show fabricated zero counters", async () => {
  const env = await setup(null, 403);
  assert.equal(env.element("backends").textContent, "—");
  assert.equal(env.element("status").textContent, "Unavailable");
  assert.match(env.element("error-detail").textContent, /Admin access was denied/);
  assert.match(env.element("routes").innerHTML, /Status not loaded/);
});

test("refreshes do not overlap and time out", async () => {
  const env = await setup();
  env.respond(null, "timeout");
  const pending = env.ui.load();
  const requestCount = env.requests.length;
  await env.ui.load();
  assert.equal(env.requests.length, requestCount);
  assert.equal(env.element("refresh").attributes.get("aria-disabled"), "true");
  await env.fire(10000);
  await pending;
  assert.equal(env.element("refresh").attributes.get("aria-disabled"), "false");
  assert.match(env.element("error-detail").textContent, /10 seconds/);
  assert.equal(env.element("status").textContent, "Stale data");
});

test("paused and hidden pages stop polling and resume explicitly", async () => {
  const env = await setup();
  env.element("auto-refresh").checked = false;
  await env.element("auto-refresh").emit("change");
  assert.equal(env.element("status").textContent, "Paused");
  assert.equal(env.timers.size, 0);
  env.document.hidden = true;
  env.element("auto-refresh").checked = true;
  await env.element("auto-refresh").emit("change");
  assert.equal(env.timers.size, 0);
  const count = env.requests.length;
  env.document.hidden = false;
  await env.document.emit("visibilitychange");
  assert.equal(env.requests.length, count + 1);
  assert.equal(env.timers.size, 1);
});

test("unchanged tables are not rebuilt on each update", async () => {
  const env = await setup();
  const rows = env.element("routes").writes;
  const runtime = env.element("runtime").writes;
  await env.ui.load();
  assert.equal(env.element("routes").writes, rows);
  assert.equal(env.element("runtime").writes, runtime);
});

test("backend fields are escaped in both text and attributes", async () => {
  const data = fixture(1);
  data.routes[0].name = '<img src=x onerror="alert(1)">';
  data.routes[0].id = '"><svg onload=alert(1)>';
  data.routes[0].domain = "<script>alert(1)</script>";
  const env = await setup(data);
  const rows = env.element("routes").innerHTML;
  assert.doesNotMatch(rows, /<img|<svg|<script/);
  assert.match(rows, /&lt;img/);
  assert.match(rows, /&quot;&gt;&lt;svg/);
  assert.equal(env.ui.bytes(0), "0 B");
  assert.equal(env.ui.bytes(undefined), "—");
  assert.equal(env.ui.uptime(3661), "1h 1m");
});
