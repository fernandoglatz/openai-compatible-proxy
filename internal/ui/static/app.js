// Session dashboard. Every value shown comes from requests (prompts included), so the
// page only ever sets textContent: no innerHTML anywhere.
"use strict";

const $ = (id) => document.getElementById(id);
let clockOffset = 0;        // server time minus browser time
let timer = null;
let authMethod = "";

async function api(method, path, body) {
  const options = { method, headers: {}, credentials: "same-origin" };
  if (method !== "GET") options.headers["X-Requested-With"] = "dashboard";
  if (body !== undefined) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(body);
  }
  const response = await fetch("api/" + path, options);
  let data = {};
  try { data = await response.json(); } catch (_) { /* empty body */ }
  if (!response.ok) {
    const error = new Error(data.error || response.statusText);
    error.status = response.status;
    error.data = data;
    throw error;
  }
  return data;
}

function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs)) {
    if (key === "class") node.className = value;
    else if (key === "title") node.title = value;
    else if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
    else node.setAttribute(key, value);
  }
  for (const child of children) {
    if (child === null || child === undefined) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

function toast(message) {
  const box = $("toast");
  box.textContent = message;
  box.hidden = false;
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => { box.hidden = true; }, 6000);
}

function serverNow() { return Date.now() + clockOffset; }

function duration(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return s + "s";
  const m = Math.floor(s / 60);
  if (m < 60) return m + "m " + (s % 60) + "s";
  return Math.floor(m / 60) + "h " + (m % 60) + "m";
}

function shortSession(key) {
  const id = key.replace(/^sid:/, "").replace(/^ip:/, "ip ");
  return id.length > 22 ? id.slice(0, 10) + "…" + id.slice(-8) : id;
}

async function action(path, body, confirmText) {
  if (confirmText && !confirm(confirmText)) return;
  try {
    await api("POST", path, body);
  } catch (error) {
    toast(error.message);
  }
  refresh();
}

function sessionRow(session, state) {
  const key = session.session;
  const encoded = encodeURIComponent(key);
  let since = null;
  let label = session.state;
  if (session.state === "running" && state.running) {
    since = "running " + duration(serverNow() - Date.parse(state.running.since));
  } else if (session.state === "waiting") {
    const first = state.queue.find((entry) => entry.session === key);
    label = "waiting #" + session.queue_position;
    since = first ? "waiting " + duration(serverNow() - Date.parse(first.since)) : "";
  } else if (session.state === "holding" && state.hold) {
    since = "holds " + duration(Date.parse(state.hold.until) - serverNow()) + " more";
  } else {
    since = duration(serverNow() - Date.parse(session.last_seen)) + " ago";
  }

  const actions = el("td", { class: "actions" });
  if (session.state === "running") {
    actions.append(el("button", { class: "danger", title: "Stop the running generation", onclick: () => action("sessions/" + encoded + "/stop", undefined, "Stop the running generation of " + shortSession(key) + "?") }, "Stop"));
  }
  if (session.state === "holding") {
    actions.append(el("button", { title: "Let the next session in now", onclick: () => action("end-hold") }, "End hold"));
  }
  if (session.waiting_requests > 0) {
    actions.append(
      el("button", { title: "Move to the front of the queue", onclick: () => action("sessions/" + encoded + "/prioritize") }, "↑"),
      el("button", { class: "danger", title: "Drop its waiting requests", onclick: () => action("sessions/" + encoded + "/drop", undefined, "Drop the waiting requests of " + shortSession(key) + "?") }, "✕"),
    );
  }

  const waiting = session.waiting_requests > 1 ? " (" + session.waiting_requests + " req)" : "";
  return el("tr", {},
    el("td", { class: "mono", title: key }, shortSession(key)),
    el("td", {}, el("span", { class: "badge " + session.state }, label + waiting)),
    el("td", { class: "muted-text time" }, since),
    el("td", { class: "preview", title: session.preview }, session.preview || "—"),
    el("td", { class: "mono model", title: session.model }, session.model || "—"),
    el("td", { class: "muted-text", title: session.client }, (session.client || "—").split(" ")[0]),
    el("td", {}, session.turns || "—"),
    el("td", { class: "outcome-" + (session.last_outcome || "").replace(" ", "-") }, session.last_outcome || "—"),
    actions,
  );
}

function modelRow(model, hostUp) {
  const actions = el("td", { class: "actions" });
  if (model.loaded) {
    for (const instance of model.instance_ids) {
      actions.append(el("button", { title: instance, onclick: () => action("models/unload", { instance_id: instance }, "Unload " + instance + "?") }, "Unload"));
    }
  } else {
    actions.append(el("button", { onclick: () => action("models/load", { model: model.id }) }, "Load"));
  }
  // Model actions never wake the host, so they are only offered while it is up.
  for (const button of actions.querySelectorAll("button")) {
    button.disabled = !hostUp;
    if (!hostUp) button.title = "LM Studio is unreachable: wake the PC first";
  }
  return el("tr", {},
    el("td", { title: model.id }, model.display_name || model.id, el("div", { class: "mono muted-text" }, model.id)),
    el("td", { class: "muted-text" }, model.type),
    el("td", {}, model.loaded ? el("span", { class: "badge running" }, "loaded") : el("span", { class: "badge idle" }, "not loaded")),
    actions,
  );
}

function render(state) {
  clockOffset = Date.parse(state.now) - Date.now();

  const host = $("host");
  host.className = "pill " + (state.host.reachable ? "up" : "down");
  host.textContent = state.host.reachable ? "LM Studio up" : "LM Studio unreachable (asleep?)";

  $("pause").hidden = state.paused || !state.scheduler_enabled;
  $("resume").hidden = !state.paused;
  $("end-hold").hidden = !state.hold;
  $("paused-banner").hidden = !state.paused;
  $("disabled-banner").hidden = state.scheduler_enabled;

  const sessions = $("sessions");
  sessions.replaceChildren(...state.sessions.map((session) => sessionRow(session, state)));
  $("no-sessions").hidden = state.sessions.length > 0;
  const busy = state.sessions.filter((s) => s.state !== "idle").length;
  $("session-count").textContent = state.sessions.length + " tracked · " + busy + " active · " + state.queue.length + " queued";

  $("models").replaceChildren(...state.models.map((model) => modelRow(model, state.host.reachable)));
}

async function refresh() {
  try {
    render(await api("GET", "state"));
  } catch (error) {
    if (error.status === 401) {
      showLogin(error.data && error.data.password_login);
      return;
    }
    toast("Could not load state: " + error.message);
  }
  schedule();
}

function schedule() {
  clearTimeout(timer);
  timer = setTimeout(refresh, document.hidden ? 10000 : 1000);
}

function showLogin(passwordLogin) {
  clearTimeout(timer);
  $("dashboard").hidden = true;
  $("controls").hidden = true;
  $("login").hidden = !passwordLogin;
  $("no-login").hidden = !!passwordLogin;
  if (passwordLogin) $("password").focus();
}

async function start() {
  try {
    const session = await api("GET", "session");
    authMethod = session.method;
    if (!session.authenticated) {
      showLogin(session.password_login);
      return;
    }
  } catch (error) {
    toast(error.message);
    return;
  }
  $("login").hidden = true;
  $("no-login").hidden = true;
  $("dashboard").hidden = false;
  $("controls").hidden = false;
  $("logout").hidden = authMethod !== "password";
  refresh();
}

$("login").addEventListener("submit", async (event) => {
  event.preventDefault();
  $("login-error").textContent = "";
  try {
    await api("POST", "login", { password: $("password").value });
    $("password").value = "";
    start();
  } catch (error) {
    $("login-error").textContent = error.message;
  }
});
$("pause").addEventListener("click", () => action("pause"));
$("resume").addEventListener("click", () => action("resume"));
$("end-hold").addEventListener("click", () => action("end-hold"));
$("wake").addEventListener("click", () => action("wake", undefined, "Send the Wake-on-LAN packet to the LM Studio host?"));
$("logout").addEventListener("click", async () => {
  await api("POST", "logout").catch(() => {});
  location.reload();
});
document.addEventListener("visibilitychange", () => { if (!document.hidden) refresh(); });

start();
