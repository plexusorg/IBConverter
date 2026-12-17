import { Call, Clipboard, Events } from "/wails/runtime.js";

const call = (method, ...args) =>
  Call.ByName(`github.com/plexusorg/IBConverter/internal/gui.Service.${method}`, ...args);

const $ = (id) => document.getElementById(id);
const input = $("input");
const output = $("output");
const format = $("format");
const status = $("status");
const warningsButton = $("warnings");
const copyButton = $("copy");
const saveButton = $("save");
const readyText = status.textContent;

const ua = navigator.userAgent;
document.documentElement.dataset.platform =
  ua.includes("Windows") ? "windows" : ua.includes("Mac") ? "mac" : "linux";

call("AccentColor").then((color) => {
  if (color) document.documentElement.style.setProperty("--accent", color);
});

let warnings = [];
let loadedName = "";
let latest = 0;
let timer;

function show({ yaml = "", fmt = "", text = readyText, warn = [] } = {}) {
  output.value = yaml;
  format.textContent = fmt;
  format.title = fmt;
  status.textContent = text;
  status.title = text;
  warnings = warn;
  warningsButton.textContent = `Warnings (${warn.length})`;
  warningsButton.disabled = warn.length === 0;
  copyButton.disabled = saveButton.disabled = yaml === "";
}

async function convert() {
  const text = input.value;
  if (text.trim() === "") {
    show();
    return;
  }
  const id = ++latest;
  const res = await call("Convert", text, {
    NumericLabels: $("numeric").checked,
    IncludeExpired: $("expired").checked,
    KeepInvalidIPs: $("invalid").checked,
  });
  if (id !== latest) return; // a newer conversion has started
  if (res.error) {
    show({ text: `Error: ${res.error}` });
    return;
  }
  const summary = loadedName ? `Loaded ${loadedName}. ${res.summary}` : res.summary;
  show({ yaml: res.yaml, fmt: res.format, text: summary, warn: res.warnings });
}

function load(file) {
  if (!file) return;
  loadedName = file.name;
  input.value = file.text;
  convert();
}

const fail = (what) => (err) => {
  status.textContent = `Couldn't ${what}: ${err?.message ?? err}`;
};

function openFile() {
  call("OpenFile").then(load, fail("open the file"));
}

function saveFile() {
  if (saveButton.disabled) return;
  call("SaveFile", output.value).then((name) => {
    if (name) status.textContent = `Saved ${name}`;
  }, fail("save the file"));
}

input.addEventListener("input", () => {
  loadedName = "";
  clearTimeout(timer);
  timer = setTimeout(convert, 120);
});
for (const id of ["numeric", "expired", "invalid"]) {
  $(id).addEventListener("change", convert);
}

$("open").addEventListener("click", openFile);
$("clear").addEventListener("click", () => {
  input.value = "";
  loadedName = "";
  convert();
  input.focus();
});
copyButton.addEventListener("click", () => {
  Clipboard.SetText(output.value).then(() => {
    status.textContent = "Copied to clipboard.";
  }, fail("copy"));
});
saveButton.addEventListener("click", saveFile);

warningsButton.addEventListener("click", () => {
  const list = $("warnings-list");
  list.replaceChildren(...warnings.map((w) => {
    const li = document.createElement("li");
    li.textContent = w;
    return li;
  }));
  $("warnings-dialog").querySelector("h2").textContent = `Warnings (${warnings.length})`;
  $("warnings-dialog").showModal();
});

document.addEventListener("keydown", (e) => {
  if (!(e.ctrlKey || e.metaKey)) return;
  const key = e.key.toLowerCase();
  if (key === "o") {
    e.preventDefault();
    openFile();
  } else if (key === "s") {
    e.preventDefault();
    saveFile();
  }
});

Events.On("file-loaded", (e) => load(e.data));
Events.On("load-error", (e) => fail("open the file")(e.data));
