"use strict";

const theme = document.querySelector("#theme");
const rootStyle = document.documentElement.style;
theme.querySelector(`[value="${rootStyle.colorScheme || "system"}"]`).checked = true;
theme.hidden = false;
theme.onchange = event => {
  const choice = event.target.value;
  rootStyle.colorScheme = choice === "system" ? "" : choice;
  try {
    if (choice === "system") localStorage.removeItem(themeKey);
    else localStorage.setItem(themeKey, choice);
  } catch { /* The current page still uses the selected theme. */ }
};

const editor = document.querySelector("#editor");
const proxy = document.querySelector("#proxy");
const servers = document.querySelector("#servers-list");
const output = document.querySelector("#json");
const issue = document.querySelector("#issue");
const copy = document.querySelector("#copy-btn");
const download = document.querySelector("#download-btn");
const filters = { toolFilter: "Tools", resourceFilter: "Resources", promptFilter: "Prompts" };
const booleans = ["autoReconnect", "logEnabled", "panicIfInvalid"];
const field = (root, name) => root.querySelector(`[name="${name}"]`);
const value = (root, name) => field(root, name).value.trim();
const lines = input => input.value.split("\n").map(line => line.trim()).filter(Boolean);

function addOptions(root) {
  const container = root.querySelector(".options");
  container.append(document.querySelector("#options-template").content.cloneNode(true));
  const inherit = root === proxy ? "Default (off)" : "Inherit";
  for (const key of booleans) {
    field(root, key).append(new Option(inherit, ""), new Option("On", "true"), new Option("Off", "false"));
  }
  if (root !== proxy) {
    const auth = field(root, "auth");
    auth.prepend(new Option("Inherit", ""));
    auth.value = "";
    field(root, "pingInterval").placeholder = "Inherit";
    field(root, "reconnectInterval").placeholder = "Inherit";
  }
  for (const [key, title] of Object.entries(filters)) {
    const mode = document.createElement("select");
    mode.name = key;
    mode.append(new Option(root === proxy ? "No filter" : "Inherit", ""),
      new Option("Allow only", "allow"), new Option("Block", "block"));
    const label = document.createElement("label");
    label.append(title, mode);
    const list = document.createElement("textarea");
    list.name = key + "List";
    list.rows = 2;
    const group = document.createElement("label");
    group.append(title + " (one per line)", list);
    group.hidden = true;
    container.append(label, group);
  }
}

const collections = { args: "Arguments", env: "Environment variables", headers: "HTTP headers" };

function addRow(group, initial = "") {
  const row = document.createElement("div");
  row.className = "pair";
  const { field, label } = group.dataset;
  function input(placeholder) {
    const control = document.createElement("input");
    control.placeholder = placeholder;
    control.setAttribute("aria-label", placeholder);
    row.append(control);
    return control;
  }
  if (field !== "args") input(label + " name");
  input(field === "args" ? "Argument" : label + " value").value = initial;
  const remove = document.querySelector("#server-template").content.querySelector(".remove").cloneNode(true);
  remove.title = "Remove " + label.toLowerCase();
  remove.setAttribute("aria-label", remove.title);
  remove.onclick = () => {
    row.remove();
    group.querySelector("button").focus();
    update();
  };
  row.append(remove);
  group.append(row);
  return row;
}

function addServer(example = false) {
  const server = document.querySelector("#server-template").content.firstElementChild.cloneNode(true);
  addOptions(server);
  for (const group of server.querySelectorAll(".collection")) {
    const header = document.createElement("div");
    const add = document.createElement("button");
    add.type = "button";
    add.textContent = "+ Add " + group.dataset.label.toLowerCase();
    add.onclick = () => {
      addRow(group).firstElementChild.focus();
      update();
    };
    header.append(collections[group.dataset.field], add);
    group.append(header);
  }
  if (example) {
    field(server, "key").value = "fetch";
    field(server, "command").value = "uvx";
    field(server, "timeout").value = "60s";
    addRow(server.querySelector('[data-field="args"]'), "mcp-server-fetch");
  }
  server.querySelector(":scope > .remove").onclick = () => {
    const next = server.nextElementSibling;
    server.remove();
    update();
    notify("Server removed", () => {
      servers.insertBefore(server, next);
      update();
      server.scrollIntoView({ block: "nearest" });
    });
  };
  servers.append(server);
  update();
  if (!example) {
    server.scrollIntoView({ block: "start" });
    field(server, "key").focus({ preventScroll: true });
  }
}

function invalid(input, message) {
  if (input.hasAttribute("aria-invalid")) return;
  input.setAttribute("aria-invalid", "true");
  const error = document.createElement("span");
  error.className = "error";
  error.textContent = message;
  error.id = "error-" + editor.querySelectorAll(".error").length;
  input.setAttribute("aria-describedby", error.id);
  const pair = input.closest(".pair");
  if (pair) pair.after(error);
  else input.after(error);
}

function required(root, name, title) {
  const text = value(root, name);
  if (!text) invalid(field(root, name), title + " is required.");
  return text;
}

function httpURL(input) {
  const raw = input.value.trim();
  try {
    const url = new URL(raw);
    if (/^https?:\/\/[^/]/i.test(raw) && !/[\s\\]|%(?![\da-f]{2})/i.test(raw)) return url;
  } catch { /* Display a field error without echoing credentials. */ }
  invalid(input, "Enter a full HTTP or HTTPS URL.");
}

function durations(root, target, names) {
  for (const name of names) {
    const text = value(root, name);
    if (!text) continue;
    // Go durations accept multiple units, e.g. 1m30s, but not bare seconds.
    if (!/^(?:0|(?:(?:\d+(?:\.\d*)?|\.\d+)(?:ns|us|µs|μs|ms|s|m|h))+)$/.test(text)) {
      invalid(field(root, name), "Use a duration such as 500ms, 30s or 1m.");
    }
    target[name] = text;
  }
}

function readOptions(root, target) {
  const options = {};
  if (root === proxy) durations(root, target, ["startupGracePeriod"]);
  else if (field(root, "disabled").checked) options.disabled = true;
  durations(root, options, ["pingInterval", "reconnectInterval"]);
  for (const key of booleans) {
    const choice = value(root, key);
    if (choice) options[key] = choice === "true";
  }

  // Omitting authTokens inherits the proxy tokens. An empty list explicitly clears them.
  const auth = value(root, "auth");
  const tokens = field(root, "authTokens");
  tokens.parentElement.hidden = auth !== "tokens";
  if (auth === "tokens") {
    options.authTokens = lines(tokens);
    if (!options.authTokens.length) invalid(tokens, "Add at least one bearer token.");
  } else if (auth === "off" && root !== proxy) {
    options.authTokens = [];
  }
  for (const key of Object.keys(filters)) {
    const mode = value(root, key);
    const input = field(root, key + "List");
    input.parentElement.hidden = !mode;
    if (mode) {
      const list = lines(input);
      if (mode === "allow" && !list.length) invalid(input, "Enter at least one item to allow.");
      options[key] = { mode, list };
    }
  }
  if (Object.keys(options).length) target.options = options;
}

function readMap(server, key) {
  const rows = server.querySelectorAll(`[data-field="${key}"] .pair`);
  if (!rows.length) return;
  const result = Object.create(null);
  const names = new Set();
  for (const row of rows) {
    const [input, data] = row.querySelectorAll("input");
    const name = input.value.trim();
    const id = key === "headers" ? name.toLowerCase() : name;
    if (!name || name.includes("=")) invalid(input, "Enter a name without an equals sign.");
    if (names.has(id)) invalid(input, "This name is already in use.");
    names.add(id);
    result[name] = data.value;
  }
  return result;
}

function readOAuth(server) {
  const enabled = field(server, "oauth").checked;
  server.querySelector(".oauth").hidden = !enabled;
  if (!enabled) return;
  const oauth = {};
  for (const key of ["clientId", "clientSecret", "redirectUri", "callbackListen", "authServerMetadataUrl"]) {
    if (value(server, key)) oauth[key] = value(server, key);
  }
  const scopes = lines(field(server, "scopes"));
  if (scopes.length) oauth.scopes = scopes;
  if (field(server, "pkceDisabled").checked) oauth.pkceDisabled = true;
  if (oauth.clientSecret && !oauth.clientId) invalid(field(server, "clientId"), "A client secret needs a client ID.");
  if (oauth.authServerMetadataUrl) httpURL(field(server, "authServerMetadataUrl"));

  const loopback = /^(?:localhost|127(?:\.\d{1,3}){3}|\[::1\])$/i;
  if (oauth.callbackListen) {
    const match = oauth.callbackListen.match(/^(.+):(\d+)$/);
    if (!match || !loopback.test(match[1]) || +match[2] < 1 || +match[2] > 65535) {
      invalid(field(server, "callbackListen"), "Use a loopback address with a port, e.g. 127.0.0.1:8090.");
    }
    if (!oauth.redirectUri) invalid(field(server, "redirectUri"), "Set a redirect URI for the callback listener.");
  }
  if (oauth.redirectUri) {
    const input = field(server, "redirectUri");
    const url = httpURL(input);
    if (url) {
      const local = url.protocol === "http:" && loopback.test(url.hostname);
      const port = /^https?:\/\/[^/]+:(\d+)\//i.exec(oauth.redirectUri);
      if (url.pathname === "/" || url.search || url.hash || url.username || url.password || url.port === "0") {
        invalid(input, "Include a callback path without credentials, query or fragment.");
      } else if (oauth.callbackListen ? !local && url.protocol !== "https:" : !local || !port) {
        invalid(input, "Use HTTP on loopback with a port, or set a callback listener for HTTPS.");
      }
    }
  }
  return oauth;
}

function readServer(root) {
  const transportType = value(root, "transportType");
  const local = transportType === "stdio";
  root.querySelector(".local").hidden = !local;
  root.querySelector(".remote").hidden = local;
  root.querySelector(".transport-icon use").setAttribute("href", local ? "#terminal" : "#globe");
  root.querySelector(".tag").textContent = transportType;
  const server = { transportType };
  if (local) {
    server.command = required(root, "command", "Command");
    const args = [...root.querySelectorAll('[data-field="args"] input')].map(input => input.value);
    if (args.length) server.args = args;
    server.env = readMap(root, "env");
  } else {
    server.url = value(root, "url");
    httpURL(field(root, "url"));
    server.headers = readMap(root, "headers");
    server.oauth = readOAuth(root);
  }
  durations(root, server, ["timeout"]);
  readOptions(root, server);
  return server;
}

// ServeMux compares URL-decoded path segments. An encoded slash remains inside its segment.
function routePath(name) {
  return name.split("/").map(part => {
    try { part = decodeURIComponent(part); }
    catch { /* Keep literal percent signs. */ }
    if (part === "." || part === "..") return "%2E".repeat(part.length);
    return encodeURIComponent(part);
  }).join("/");
}

function configuration() {
  const mcpProxy = {
    baseURL: value(proxy, "baseURL"),
    addr: required(proxy, "addr", "Listen address"),
    name: required(proxy, "name", "Proxy name"),
    version: required(proxy, "version", "Version"),
    type: proxy.querySelector('[name="type"]:checked').value,
  };
  const base = httpURL(field(proxy, "baseURL"));
  const suffix = mcpProxy.type === "sse" ? "sse" : "mcp";
  const address = mcpProxy.addr.match(/^(?:\[[\da-f:]+\]|[^\s/:]*):(\d+)$/i);
  if (!address || +address[1] > 65535) invalid(field(proxy, "addr"), "Use host:port or :port, e.g. :9090.");
  readOptions(proxy, mcpProxy);

  const mcpServers = Object.create(null);
  const routes = new Set();
  for (const root of servers.children) {
    const input = field(root, "key");
    const name = input.value;
    root.querySelector("strong").textContent = name || "New server";
    if (/[\s\\{}\p{Cc}]/u.test(name) || name.split("/").some(part => !part || part === "." || part === "..")) {
      invalid(input, "Use a relative path like fetch or team/files, without spaces or empty segments.");
    }
    const server = readServer(root);
    const route = routePath(name);
    if (Object.hasOwn(mcpServers, name)) invalid(input, "Choose a unique server name.");
    if (!server.options?.disabled) {
      if (routes.has(route)) invalid(input, "This route matches another enabled server.");
      routes.add(route);
    }
    const endpoint = root.querySelector(".endpoint");
    endpoint.hidden = !base || !!server.options?.disabled || input.hasAttribute("aria-invalid");
    if (!endpoint.hidden) {
      const path = `${base.pathname}/${route}/${suffix}`.replace(/\/{2,}/g, "/");
      endpoint.querySelector("code").textContent = base.origin + path;
    }
    if (name && !Object.hasOwn(mcpServers, name)) mcpServers[name] = server;
  }
  return { mcpProxy, mcpServers };
}

// Only text nodes receive user input. CSS counters keep line numbers out of copied JSON.
function render(json) {
  const fragment = document.createDocumentFragment();
  const rows = json.split("\n");
  for (const [index, text] of rows.entries()) {
    if (index) fragment.append("\n");
    const line = document.createElement("span");
    line.className = "line";
    let offset = 0;
    for (const match of text.matchAll(/"(?:\\.|[^"\\])*"|true|false/g)) {
      const token = document.createElement("span");
      token.textContent = match[0];
      line.append(text.slice(offset, match.index), token);
      offset = match.index + match[0].length;
      token.className = text[offset] === ":" ? "key" : match[0][0] === '"' ? "string" : "bool";
    }
    line.append(text.slice(offset));
    fragment.append(line);
  }
  output.replaceChildren(fragment);
  document.querySelector("#lines").textContent = rows.length + " lines";
}

function update() {
  for (const input of editor.querySelectorAll("[aria-invalid]")) {
    input.removeAttribute("aria-invalid");
    input.removeAttribute("aria-describedby");
  }
  editor.querySelectorAll(".error").forEach(error => error.remove());
  render(JSON.stringify(configuration(), null, 2));
  document.querySelector("#count").textContent = servers.childElementCount;
  const errors = editor.querySelectorAll(".error").length;
  copy.disabled = download.disabled = document.querySelector("#valid").hidden = errors > 0;
  issue.hidden = !errors;
  issue.textContent = `Fix ${errors} field${errors === 1 ? "" : "s"} to export`;
}

let noticeTimer;
function notify(message, undo) {
  const notice = document.querySelector("#notice");
  notice.querySelector("span").textContent = message;
  const button = notice.querySelector("button");
  button.hidden = !undo;
  button.onclick = () => {
    undo();
    notice.hidden = true;
  };
  notice.hidden = false;
  clearTimeout(noticeTimer);
  noticeTimer = setTimeout(() => { notice.hidden = true; button.onclick = null; }, undo ? 7000 : 2500);
}

issue.onclick = () => {
  const input = editor.querySelector("[aria-invalid]");
  for (let node = input.parentElement; node !== editor; node = node.parentElement) {
    if (node.tagName === "DETAILS") node.open = true;
  }
  input.focus();
};
copy.onclick = async () => {
  try {
    await navigator.clipboard.writeText(output.textContent);
    notify("Configuration copied");
  } catch {
    window.getSelection().selectAllChildren(output);
    notify("JSON selected. Use your device’s copy command.");
  }
};
download.onclick = () => {
  const link = document.createElement("a");
  link.href = URL.createObjectURL(new Blob([output.textContent + "\n"], { type: "application/json" }));
  link.download = "config.json";
  link.click();
  setTimeout(() => URL.revokeObjectURL(link.href), 1000);
};

editor.onsubmit = event => event.preventDefault();
editor.oninput = update;
document.querySelector("#add").onclick = () => addServer();
addOptions(proxy);
addServer(true);
