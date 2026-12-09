"use strict";

const el = (id) => document.getElementById(id);
const feed = el("feed");
const message = el("message");
const profile = el("profile");
const send = el("send");
const notice = el("notice");
const clock = new Intl.DateTimeFormat(undefined, {hour: "numeric", minute: "2-digit"});
const history = [];
const downloads = [];
let model = "";
let active = null;
let turnNumber = 0;
let connectionsRevision = 0;
const connectingServers = new Set();

el("host").textContent = location.host;

function setNotice(text, isError = false) {
  notice.textContent = text;
  notice.hidden = !text;
  notice.classList.toggle("error", isError);
}

function updateSend() {
  send.disabled = active !== null || !message.value.trim();
}

async function request(path, options = {}) {
  const response = await fetch(path, {mode: "same-origin", redirect: "error", cache: "no-store", ...options});
  if (!response.ok) {
    let detail = "";
    if (response.headers.get("Content-Type")?.includes("application/json")) {
      const body = await response.json().catch(() => null);
      if (typeof body?.error?.message === "string") detail = body.error.message;
    }
    throw new Error(detail || "Request failed (HTTP " + response.status + ").");
  }
  return response;
}

async function findModel() {
  const response = await request("/v1/models");
  const id = (await response.json()).data?.[0]?.id;
  if (typeof id !== "string" || !id.trim()) throw new Error("No agent model was listed.");
  model = id;
  el("model").textContent = id;
  el("model").classList.add("ready");
}

async function refreshConnections() {
  const revision = ++connectionsRevision;
  const response = await request("/api/mcp/servers", {headers: {"X-AgentPlane-UI": "1"}});
  const servers = await response.json();
  if (revision !== connectionsRevision) return;
  const list = el("connection-list");
  list.replaceChildren();
  el("connections").hidden = servers.length === 0;
  for (const server of servers) {
    const row = document.createElement("li");
    const name = document.createElement("span");
    name.textContent = server.name;
    const control = document.createElement("button");
    control.type = "button";
    const pending = server.status === "connecting" || connectingServers.has(server.name);
    control.textContent = server.status === "connected" ? "Connected" : pending ? "Connecting…" : "Connect";
    control.disabled = server.status === "connected" || !server.can_connect || pending;
    control.setAttribute("aria-label", control.textContent + " · " + server.name);
    control.addEventListener("click", async () => {
      connectingServers.add(server.name);
      control.disabled = true;
      control.textContent = "Connecting…";
      const notice = el("connection-notice");
      notice.hidden = false;
      notice.textContent = "Complete authorization in your browser.";
      try {
        await request("/api/mcp/connect", {
          method: "POST", headers: {"X-AgentPlane-UI": "1", "Content-Type": "application/json"},
          body: JSON.stringify({name: server.name})
        });
        notice.textContent = server.name + " is connected.";
      } catch (error) {
        notice.textContent = error.message;
      } finally {
        connectingServers.delete(server.name);
        refreshConnections().catch(() => {});
      }
    });
    row.append(name, control);
    list.append(row);
  }
}

function showMessage(role, text) {
  el("empty-chat").hidden = true;
  const entry = document.createElement("article");
  entry.className = "message " + role;
  const head = document.createElement("div");
  head.className = "message-head";
  head.append(role === "user" ? "You" : model);
  const time = document.createElement("time");
  const now = new Date();
  time.dateTime = now.toISOString();
  time.textContent = clock.format(now);
  head.append(time);
  const bubble = document.createElement("p");
  bubble.className = "bubble";
  bubble.textContent = text;
  entry.append(head, bubble);
  feed.append(entry);
  feed.scrollTop = feed.scrollHeight;
  return entry;
}

function tracePath(id) {
  return "/ui/traces/" + encodeURIComponent(id);
}

function postControl(path, signal) {
  return request(path, {
    method: "POST",
    headers: {"Content-Type": "application/json", "X-AgentPlane-UI": "1"},
    body: "{}",
    signal
  });
}

function discardTrace(turn) {
  if (!turn.id) return;
  const id = turn.id;
  turn.id = "";
  return fetch(tracePath(id), {
    method: "DELETE", mode: "same-origin", redirect: "error", keepalive: true,
    headers: {"X-AgentPlane-UI": "1"}
  }).catch(() => {});
}

function openInPerfetto(blob, title, fileName, done) {
  const origin = "https://ui.perfetto.dev";
  const viewer = window.open(origin, "_blank");
  if (!viewer) {
    done("Allow pop-ups to open Perfetto, or use the download arrow.");
    return;
  }

  const controller = new AbortController();
  const {signal} = controller;
  const ping = setInterval(() => {
    if (viewer.closed) finish("Perfetto tab closed.");
    else viewer.postMessage("PING", origin);
  }, 250);
  const timeout = setTimeout(() => finish("Perfetto timed out. Try again or download the trace."), 30000);

  function finish(error) {
    clearInterval(ping);
    clearTimeout(timeout);
    controller.abort();
    done(error);
  }

  async function onMessage(event) {
    if (event.origin !== origin || event.source !== viewer || event.data !== "PONG") return;
    window.removeEventListener("message", onMessage);
    clearInterval(ping);
    try {
      const buffer = await blob.arrayBuffer();
      if (signal.aborted) return;
      if (viewer.closed) {
        finish("Perfetto tab closed.");
        return;
      }
      viewer.postMessage({perfetto: {buffer, title, fileName}}, origin, [buffer]);
      finish();
    } catch {
      if (!signal.aborted) finish("Could not open the trace. Try again or download it.");
    }
  }
  window.addEventListener("message", onMessage, {signal});
  window.addEventListener("pagehide", () => finish(), {signal});
}

function addTrace(blob, number, draft) {
  const url = URL.createObjectURL(blob);
  downloads.push(url);
  const li = document.createElement("li");
  const turn = "Turn " + number;
  const open = document.createElement("button");
  open.type = "button";
  const firstWords = draft.trim().split(/\s+/, 6).join(" ");
  const preview = firstWords.match(/^.{0,80}/u)[0];
  open.title = preview.replace(/[\s.…]+$/u, "") + "…";
  open.setAttribute("aria-label", "Open Agent Trace for turn " + number + " in a new Perfetto tab");
  open.append("Agent Trace");
  const detail = document.createElement("span");
  detail.className = "trace-detail";
  detail.textContent = turn + " · Perfetto";
  open.append(detail);

  const link = document.createElement("a");
  link.href = url;
  link.download = "agent-trace-turn-" + number + ".pftrace";
  link.setAttribute("aria-label", "Download Agent Trace for turn " + number);
  link.title = "Download trace";
  link.textContent = "↓";

  open.addEventListener("click", () => {
    open.disabled = true;
    detail.textContent = turn + " · Opening Perfetto…";
    openInPerfetto(blob, "Agent Trace · " + turn, link.download, (error) => {
      open.disabled = false;
      detail.textContent = turn + " · " + (error || "Perfetto");
    });
  });
  li.append(open, link);
  el("trace-list").prepend(li);
  el("empty-traces").hidden = true;
}

async function sendTurn(event) {
  event.preventDefault();
  const draft = message.value;
  if (active || !draft.trim()) return;
  const turn = {number: ++turnNumber, profile: profile.checked, id: "", controller: new AbortController()};
  const signal = turn.controller.signal;
  active = turn;
  message.value = "";
  updateSend();
  const user = {role: "user", content: draft};
  const entry = showMessage("user", draft);
  let answered = false;
  try {
    if (!model) await findModel();
    const headers = {"Content-Type": "application/json"};
    if (turn.profile) {
      setNotice("Starting trace…");
      const opened = await postControl("/ui/traces", signal);
      const id = (await opened.json()).id;
      if (opened.status !== 201 || typeof id !== "string" || !/^[a-zA-Z0-9_-]+$/.test(id)) {
        throw new Error("The agent could not start a trace.");
      }
      turn.id = id;
      headers["X-AgentPlane-UI"] = "1";
      headers["X-AgentPlane-Capture"] = id;
    }
    setNotice("Waiting for " + model + "…");
    const response = await request("/v1/chat/completions", {
      method: "POST", headers, signal, body: JSON.stringify({model, messages: [...history, user]})
    });
    const reply = (await response.json()).choices?.[0]?.message?.content;
    if (typeof reply !== "string") throw new Error("The agent returned no text reply.");
    showMessage("assistant", reply);
    history.push(user, {role: "assistant", content: reply});
    answered = true;
    if (turn.profile) {
      setNotice("Finishing trace…");
      const finished = await postControl(tracePath(turn.id) + "/finish", signal);
      const blob = await finished.blob();
      if (!blob.size) throw new Error("The trace was empty.");
      addTrace(blob, turn.number, draft);
      turn.id = "";
    }
    setNotice("");
  } catch (error) {
    if (answered) {
      setNotice("Reply received. Trace unavailable. " + error.message, true);
    } else {
      entry.classList.add("failed");
      if (!message.value) message.value = draft;
      setNotice("Message unanswered. " + error.message, true);
    }
    await discardTrace(turn);
  } finally {
    active = null;
    updateSend();
    refreshConnections().catch(() => {});
  }
}

el("composer").addEventListener("submit", sendTurn);
message.addEventListener("input", updateSend);
message.addEventListener("keydown", (event) => {
  if (event.key === "Enter" && !event.shiftKey && !event.isComposing) {
    event.preventDefault();
    el("composer").requestSubmit();
  }
});
window.addEventListener("pagehide", (event) => {
  if (active) {
    active.controller.abort();
    discardTrace(active);
  }
  if (!event.persisted) downloads.forEach((url) => URL.revokeObjectURL(url));
});
findModel().catch(() => {
  if (model) return;
  el("model").textContent = "Agent unavailable";
  setNotice("Could not load the agent. Send a message to retry.", true);
});

window.addEventListener("focus", () => refreshConnections().catch(() => {}));
refreshConnections().catch(() => {});
