const assert = require("node:assert/strict");
const {readFileSync} = require("node:fs");
const path = require("node:path");
const {test} = require("node:test");
const vm = require("node:vm");

const script = readFileSync(path.join(__dirname, "browser/chat.js"), "utf8");
const origin = "https://ui.perfetto.dev";

function setup(document = {getElementById: () => new EventTarget()}) {
  const timers = new Map();
  function schedule(callback, delay) {
    timers.set(callback, delay);
    return callback;
  }
  function tick(delay) {
    for (const [callback, interval] of timers) if (interval === delay) callback();
  }
  const clear = callback => timers.delete(callback);
  const window = new EventTarget();
  const tabs = [];
  window.open = (url, target) => {
    assert.equal(url, origin);
    assert.equal(target, "_blank");
    const tab = {
      messages: [],
      postMessage(data, targetOrigin, transfer = []) {
        assert.equal(targetOrigin, origin);
        if (typeof data !== "string") assert.equal(transfer[0], data.perfetto.buffer);
        this.messages.push(structuredClone(data, {transfer}));
      }
    };
    tabs.push(tab);
    return tab;
  };
  const page = vm.createContext({
    window, document, URL, location: {host: "localhost"},
    fetch: () => new Promise(() => {}), AbortController,
    setInterval: schedule, clearInterval: clear, setTimeout: schedule, clearTimeout: clear
  });
  vm.runInContext(script, page);
  function message(source, from = origin, data = "PONG") {
    window.dispatchEvent(Object.assign(new Event("message"), {source, origin: from, data}));
  }
  return {window, tabs, open: page.openInPerfetto, addTrace: page.addTrace, message, tick, timers};
}

test("each trace button previews its own prompt and keeps the download separate", () => {
  const rows = [];
  const list = {prepend(row) { rows.unshift(row); }};
  const {addTrace, window} = setup({
    getElementById: id => id === "trace-list" ? list : new EventTarget(),
    createElement: () => Object.assign(new EventTarget(), {
      children: [],
      append(...items) { this.children.push(...items); },
      setAttribute(name, value) { this[name] = value; }
    })
  });
  const blob = new Blob(["trace"]);
  addTrace(blob, 1, "  Show\nme\t<both>  of the traces please ");
  addTrace(blob, 2, "Say hi");
  addTrace(blob, 3, "a" + "🙂".repeat(1000));
  const buttons = rows.map(row => row.children[0]);
  assert.deepEqual(buttons.map(button => button.title), [
    "a" + "🙂".repeat(79) + "…", "Say hi…", "Show me <both> of the traces…"
  ]);
  assert.equal(buttons[1]["aria-label"], "Open Agent Trace for turn 2 in a new Perfetto tab");
  assert.ok(rows.every(row => row.children[1].title === "Download trace"));
  window.dispatchEvent(new Event("pagehide"));
});

test("each Perfetto tab receives only its selected turn after its own PONG", async () => {
  const {open, tabs, message, tick, timers} = setup();
  const complete = [1, 2].map(turn => new Promise(resolve => {
    open(new Blob([String(turn)]), "Turn " + turn, turn + ".pftrace", resolve);
  }));
  assert.equal(tabs.length, 2);
  tick(250);
  message(tabs[0], "https://other.example");
  message({}, origin);
  message(tabs[0], origin, "READY");
  assert.deepEqual(tabs.map(tab => tab.messages), [["PING"], ["PING"]]);

  for (const turn of [2, 1]) {
    const tab = tabs[turn - 1];
    message(tab);
    message(tab);
    assert.equal(await complete[turn - 1], undefined);
    message(tab);
    assert.equal(tab.messages.length, 2);
    const {buffer, title, fileName} = tab.messages[1].perfetto;
    assert.equal(new TextDecoder().decode(buffer), String(turn));
    assert.equal(title, "Turn " + turn);
    assert.equal(fileName, turn + ".pftrace");
  }
  assert.equal(timers.size, 0);
});

test("blocked, closed, or unresponsive tabs allow retry", () => {
  const {window, open, tabs, message, tick, timers} = setup();
  const outcomes = [];
  const start = () => open(new Blob(["x"]), "Trace", "x.pftrace", error => outcomes.push(error));
  start();
  tabs[0].closed = true;
  tick(250);
  assert.match(outcomes[0], /closed/i);
  start();
  tick(30000);
  assert.match(outcomes[1], /timed out/i);
  message(tabs[1]);
  window.open = () => null;
  start();
  assert.match(outcomes[2], /pop-ups/i);
  assert.ok(tabs.every(tab => tab.messages.every(data => data === "PING")));
  assert.equal(timers.size, 0);
});

test("leaving the page cancels a transfer even while reading the blob", async () => {
  const {window, open, tabs, message} = setup();
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  let completions = 0;
  open({arrayBuffer: () => promise}, "Trace", "x.pftrace", () => completions++);
  message(tabs[0]);
  window.dispatchEvent(new Event("pagehide"));
  resolve(new ArrayBuffer(1));
  await promise;
  message(tabs[0]);
  assert.equal(completions, 1);
  assert.deepEqual(tabs[0].messages, []);
});
