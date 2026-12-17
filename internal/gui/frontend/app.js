import { Call, Events } from "/wails/runtime.js";

const call = (method, ...args) =>
  Call.ByName(`github.com/plexusorg/IBConverter/internal/gui.Service.${method}`, ...args);

const $ = (id) => document.getElementById(id);
const input = $("input");
const output = $("output");
const inputNote = $("input-note");
const outputNote = $("output-note");
const format = $("format");
const status = $("status");
const warningsButton = $("warnings");
const copyButton = $("copy");
const saveButton = $("save");
const readyText = status.textContent;
const count = (n) => n.toLocaleString("en-US");

const ua = navigator.userAgent;
document.documentElement.dataset.platform =
  ua.includes("Windows") ? "windows" : ua.includes("Mac") ? "mac" : "linux";

call("AccentColor").then((color) => {
  if (color) document.documentElement.style.setProperty("--accent", color);
});

let warnings = [];
let warningCount = 0;
let loadedName = "";
let latest = 0;
let timer;

function setStatus(text) {
  status.textContent = text;
  status.title = text;
}

// show puts a conversion on screen. A view from a loaded file also replaces the input box.
function show(v, fromFile = false) {
  if (fromFile) {
    loadedName = v.name;
    input.value = v.input;
    input.readOnly = v.inputPreview;
    inputNote.textContent = v.inputPreview
      ? `${v.name} is ${v.size}, too big to show here, so this is only the start of it.`
      : "";
  }
  output.value = v.yaml;
  outputNote.textContent = v.yamlPreview
    ? "This is only the start of the converted file. Save or copy to get all of it."
    : "";
  format.textContent = v.format;
  format.title = v.format;

  if (v.error) {
    setStatus(`Error: ${v.error}`);
  } else if (v.summary) {
    setStatus(loadedName ? `Loaded ${loadedName}. ${v.summary}` : v.summary);
  } else {
    setStatus(readyText);
  }

  warnings = v.warnings ?? [];
  warningCount = v.warningCount;
  warningsButton.textContent = `Warnings (${count(warningCount)})`;
  warningsButton.disabled = warningCount === 0;
  copyButton.disabled = saveButton.disabled = v.yaml === "";
}

const empty = {
  input: "", inputPreview: false, name: "", size: "", yaml: "", yamlPreview: false,
  format: "", summary: "", warnings: [], warningCount: 0, error: "",
};

function options() {
  return {
    NumericLabels: $("numeric").checked,
    IncludeExpired: $("expired").checked,
    KeepInvalidIPs: $("invalid").checked,
  };
}

// run shows the result of a call, unless a newer one has started since.
async function run(promise, fromFile = false) {
  const id = ++latest;
  const v = await promise;
  if (id === latest && v) show(v, fromFile);
}

const fail = (what) => (err) => setStatus(`Couldn't ${what}: ${err?.message ?? err}`);

function openFile() {
  run(call("OpenFile"), true).catch(fail("open the file"));
}

function saveFile() {
  if (saveButton.disabled) return;
  call("SaveFile").then((name) => {
    if (name) setStatus(`Saved ${name}`);
  }, fail("save the file"));
}

input.addEventListener("input", () => {
  loadedName = "";
  clearTimeout(timer);
  timer = setTimeout(() => run(call("Convert", input.value, options())), 120);
});
for (const id of ["numeric", "expired", "invalid"]) {
  $(id).addEventListener("change", () => run(call("SetOptions", options())));
}

$("open").addEventListener("click", openFile);
$("clear").addEventListener("click", () => {
  latest++;
  call("Clear");
  loadedName = "";
  input.readOnly = false;
  show(empty, true);
  input.focus();
});
copyButton.addEventListener("click", () => {
  call("CopyOutput").then(() => setStatus("Copied to clipboard."), fail("copy"));
});
saveButton.addEventListener("click", saveFile);

warningsButton.addEventListener("click", () => {
  const items = warnings.map((w) => {
    const li = document.createElement("li");
    li.textContent = w;
    return li;
  });
  if (warningCount > warnings.length) {
    const li = document.createElement("li");
    li.className = "more";
    li.textContent = `...and ${count(warningCount - warnings.length)} more`;
    items.push(li);
  }
  $("warnings-list").replaceChildren(...items);
  $("warnings-dialog").querySelector("h2").textContent = `Warnings (${count(warningCount)})`;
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

Events.On("file-loaded", (e) => {
  latest++;
  show(e.data, true);
});
Events.On("load-error", (e) => fail("open the file")(e.data));
