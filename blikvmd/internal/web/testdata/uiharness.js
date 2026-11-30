"use strict";

// Loads the page scripts (ui/*.js) into a Node vm context with stand-ins
// for the DOM and browser APIs, so tests can drive their state machines.
// Every element is a proxy that accepts any property and call;
// addEventListener records the handler, and dispatch(type, event) calls
// it. extra replaces or adds globals.
const vm = require("node:vm");
const fs = require("node:fs");
const path = require("node:path");

function el(name) {
  const props = new Map();
  const listeners = {};
  const fn = function () { return el(name + "()"); };
  return new Proxy(fn, {
    get(t, k) {
      if (k === Symbol.toPrimitive) return () => "";
      if (k === "listeners") return listeners;
      if (k === "addEventListener") return (type, f) => { (listeners[type] = listeners[type] || []).push(f); };
      if (k === "dispatch") return (type, e) => { for (const f of listeners[type] || []) f(e); };
      if (props.has(k)) return props.get(k);
      if (k === "then") return undefined;
      const v = el(name + "." + String(k));
      props.set(k, v);
      return v;
    },
    set(t, k, v) { props.set(k, v); return true; },
    apply() { return el(name + "()"); },
    construct() { return el("new " + name); },
  });
}

function load(extra = {}) {
  const ui = path.join(__dirname, "..", "ui");
  const ctx = {
    console, URL, URLSearchParams, Math, JSON, Number, String, Map, Set, Promise, Error, AbortController,
    TextDecoder, TextEncoder, DataView, Uint8Array, Int16Array, Float32Array, ArrayBuffer, BigInt,
    performance, queueMicrotask, ReadableStream, Blob,
    setTimeout: () => 0, clearTimeout() {}, setInterval: () => 0, clearInterval() {},
    requestAnimationFrame: () => 0,
    location: { protocol: "https:", host: "kvm", href: "https://kvm/", search: "" },
    localStorage: { getItem: () => null, setItem() {}, removeItem() {} },
    navigator: { userAgent: "node", platform: "Linux" },
    document: el("document"),
    ResizeObserver: el("ResizeObserver"), MutationObserver: el("MutationObserver"), Image: el("Image"),
    WebSocket: Object.assign(function () { return el("ws"); }, { OPEN: 1 }),
    fetch: () => new Promise(() => {}),
  };
  const win = el("window");
  ctx.addEventListener = win.addEventListener;
  ctx.removeEventListener = () => {};
  ctx.dispatchWindow = win.dispatch;
  Object.assign(ctx, extra);
  const byId = new Map();
  ctx.document.getElementById = (id) => { if (!byId.has(id)) byId.set(id, el("#" + id)); return byId.get(id); };
  ctx.document.fonts = undefined;
  ctx.window = ctx;
  ctx.globalThis = ctx;
  vm.createContext(ctx);
  for (const f of ["videoauto.js", "app.js", "mobile.js", "settings.js", "audio.js"]) {
    vm.runInContext(fs.readFileSync(path.join(ui, f), "utf8"), ctx, { filename: f });
  }
  return (expr) => vm.runInContext(expr, ctx);
}
module.exports = { load, el };
