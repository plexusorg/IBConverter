// call asks the app to run a method, and resolves with what it returns. The app answers through
// window.__ibc.reply, and sends events through window.__ibc.emit.
const pending = new Map();
const listeners = new Map();
let nextCall = 0;
window.__ibc = {
  reply(id, ok, value) {
    const p = pending.get(id);
    pending.delete(id);
    if (p) ok ? p.resolve(value) : p.reject(new Error(value));
  },
  emit(name, data) {
    for (const cb of listeners.get(name) ?? []) cb({ data });
  },
};
const call = (method, ...args) =>
  new Promise((resolve, reject) => {
    const id = ++nextCall;
    pending.set(id, { resolve, reject });
    window.ipc.postMessage(JSON.stringify({ id, method, args }));
  });
const Events = {
  On(name, cb) {
    listeners.set(name, [...(listeners.get(name) ?? []), cb]);
  },
};

const $ = (id) => document.getElementById(id);
const input = $("input");
const output = $("output");
const format = $("format");
const status = $("status");
const warningsButton = $("warnings");
const copyButton = $("copy");
const saveButton = $("save");
const openWarningsLogButton = $("open-warnings-log");
const saveWarningsLogButton = $("save-warnings-log");
const warningsLogNote = $("warnings-log-note");
const readyText = status.textContent;
const count = (n) => n.toLocaleString("en-US");

const ua = navigator.userAgent;
document.documentElement.dataset.platform =
  ua.includes("Windows") ? "windows" : ua.includes("Mac") ? "mac" : "linux";

call("AccentColor").then((color) => {
  if (color) document.documentElement.style.setProperty("--accent", color);
});

// VirtualViewer shows a file too big for a text box. It draws only the lines in view, and asks
// Go for them 256 at a time.
class VirtualViewer {
  static BLOCK_SIZE = 256;
  static MAX_CACHE_BLOCKS = 48;
  static MAX_SCROLL_PX = 8_000_000;
  static LINE_HEIGHT = 18;
  static PADDING_Y = 8;
  static OVERSCAN = 30;

  constructor(el, pane) {
    this.el = el;
    this.pane = pane;
    this.spacer = el.querySelector(".viewer-spacer");
    this.content = el.querySelector(".viewer-content");
    this.gutter = el.querySelector(".viewer-gutter");
    this.text = el.querySelector(".viewer-text");

    this.totalLines = 0;
    this.firstLine = 0;
    this.pinnedLine = -1;
    this.ignoreScroll = false;
    this.gen = 0;
    this.cache = new Map();
    this.inFlight = new Set();
    this.rafId = 0;
    this.lastRendered = null;

    this.el.addEventListener("scroll", () => {
      if (this.ignoreScroll) {
        this.ignoreScroll = false;
        return;
      }
      this.pinnedLine = -1;
      this.scheduleRender();
    }, { passive: true });
    this.el.addEventListener("wheel", (e) => this.onWheel(e), { passive: false });
    this.el.addEventListener("keydown", (e) => this.onKeyDown(e));

    if (typeof ResizeObserver !== "undefined") {
      new ResizeObserver(() => {
        if (!this.el.hidden && this.totalLines > 0) this.scheduleRender(true);
      }).observe(this.el);
    }
  }

  get realHeight() {
    return this.totalLines * VirtualViewer.LINE_HEIGHT + VirtualViewer.PADDING_Y * 2;
  }

  get scrollHeight() {
    return Math.min(this.realHeight, VirtualViewer.MAX_SCROLL_PX);
  }

  get isScaled() {
    return this.realHeight > VirtualViewer.MAX_SCROLL_PX;
  }

  load(totalLines, initialText) {
    this.gen++;
    this.totalLines = totalLines;
    this.firstLine = 0;
    this.pinnedLine = -1;
    this.ignoreScroll = false;
    this.cache.clear();
    this.inFlight.clear();
    this.lastRendered = null;

    if (initialText) {
      const lines = initialText.split("\n");
      this.storeLines(0, lines);
    }

    const digits = Math.max(2, String(totalLines).length);
    this.gutter.style.minWidth = `${digits + 2}ch`;
    this.spacer.style.height = `${this.scrollHeight}px`;
    this.el.scrollTop = 0;
    this.el.scrollLeft = 0;
    this.render(true);
  }

  clear() {
    this.gen++;
    this.totalLines = 0;
    this.firstLine = 0;
    this.cache.clear();
    this.inFlight.clear();
    this.lastRendered = null;
    this.spacer.style.height = "0px";
    this.gutter.textContent = "";
    this.text.textContent = "";
  }

  storeLines(startLine, lines) {
    const bs = VirtualViewer.BLOCK_SIZE;
    let i = 0;
    while (i < lines.length) {
      const lineNo = startLine + i;
      const blockId = Math.floor(lineNo / bs);
      const offset = lineNo - blockId * bs;
      const take = Math.min(bs - offset, lines.length - i);
      if (offset === 0 && (take === bs || lineNo + take >= this.totalLines)) {
        this.putBlock(blockId, lines.slice(i, i + take));
      }
      i += take;
    }
  }

  putBlock(blockId, lines) {
    if (this.cache.has(blockId)) this.cache.delete(blockId);
    this.cache.set(blockId, lines);
    while (this.cache.size > VirtualViewer.MAX_CACHE_BLOCKS) {
      const oldest = this.cache.keys().next().value;
      this.cache.delete(oldest);
    }
  }

  getVisibleLineCount() {
    const h = this.el.clientHeight || 600;
    return Math.max(1, Math.ceil(h / VirtualViewer.LINE_HEIGHT) + 1);
  }

  computeFirstLineFromScroll() {
    if (this.totalLines <= 0) return 0;
    const lh = VirtualViewer.LINE_HEIGHT;
    if (!this.isScaled) {
      const raw = Math.floor(Math.max(0, this.el.scrollTop - VirtualViewer.PADDING_Y) / lh);
      return Math.min(Math.max(0, this.totalLines - 1), raw);
    }
    const maxScroll = Math.max(1, this.scrollHeight - (this.el.clientHeight || 600));
    const maxFirst = Math.max(0, this.totalLines - this.getVisibleLineCount());
    const ratio = Math.min(1, Math.max(0, this.el.scrollTop / maxScroll));
    return Math.round(ratio * maxFirst);
  }

  scrollToLine(line) {
    const maxFirst = Math.max(0, this.totalLines - this.getVisibleLineCount());
    const clamped = Math.min(maxFirst, Math.max(0, line));
    this.firstLine = clamped;
    this.pinnedLine = this.isScaled ? clamped : -1;
    const targetTop = !this.isScaled
      ? clamped * VirtualViewer.LINE_HEIGHT
      : maxFirst > 0
        ? (clamped / maxFirst) * Math.max(1, this.scrollHeight - (this.el.clientHeight || 600))
        : 0;
    if (Math.abs(this.el.scrollTop - targetTop) >= 0.5) {
      this.ignoreScroll = true;
      this.el.scrollTop = targetTop;
    }
    this.render(true);
  }

  onWheel(e) {
    if (!this.isScaled || e.deltaY === 0 || e.ctrlKey || e.metaKey) return;
    e.preventDefault();
    const step = Math.sign(e.deltaY) * Math.max(1, Math.round(Math.abs(e.deltaY) / 36) * 3);
    this.scrollToLine(this.firstLine + step);
  }

  onKeyDown(e) {
    const page = Math.max(1, this.getVisibleLineCount() - 2);
    switch (e.key) {
      case "ArrowDown":
        e.preventDefault();
        this.scrollToLine(this.firstLine + 1);
        break;
      case "ArrowUp":
        e.preventDefault();
        this.scrollToLine(this.firstLine - 1);
        break;
      case "PageDown":
        e.preventDefault();
        this.scrollToLine(this.firstLine + page);
        break;
      case "PageUp":
        e.preventDefault();
        this.scrollToLine(this.firstLine - page);
        break;
      case "Home":
        if (e.ctrlKey || e.metaKey) {
          e.preventDefault();
          this.scrollToLine(0);
        }
        break;
      case "End":
        if (e.ctrlKey || e.metaKey) {
          e.preventDefault();
          this.scrollToLine(this.totalLines);
        }
        break;
    }
  }

  scheduleRender(force = false) {
    if (this.rafId) return;
    this.rafId = requestAnimationFrame(() => {
      this.rafId = 0;
      this.render(force);
    });
  }

  render(force = false) {
    if (this.totalLines <= 0) return;
    const lh = VirtualViewer.LINE_HEIGHT;
    const bs = VirtualViewer.BLOCK_SIZE;
    const visible = this.getVisibleLineCount();
    const first = this.pinnedLine >= 0 ? this.pinnedLine : this.computeFirstLineFromScroll();
    this.firstLine = first;

    const start = Math.max(0, first - VirtualViewer.OVERSCAN);
    const end = Math.min(this.totalLines, first + visible + VirtualViewer.OVERSCAN);

    const startBlock = Math.floor(start / bs);
    const endBlock = Math.floor(Math.max(start, end - 1) / bs);

    // Ask for any lines in view that haven't arrived yet.
    const missing = [];
    for (let b = startBlock; b <= endBlock; b++) {
      if (!this.cache.has(b) && !this.inFlight.has(b)) missing.push(b);
    }
    if (missing.length > 0) {
      this.fetchBlocks(missing[0], missing[missing.length - 1]);
    }

    // Put the drawn lines where they belong, also when the scroll height is scaled down.
    const topPx = this.isScaled
      ? Math.max(0, this.el.scrollTop - (first - start) * lh)
      : start * lh;
    this.content.style.transform = `translateY(${topPx}px)`;

    if (!force && this.lastRendered && this.lastRendered.start === start && this.lastRendered.end === end && missing.length === 0) {
      return;
    }

    const outLines = [];
    const nums = [];
    let allPresent = true;
    for (let line = start; line < end; line++) {
      nums.push(line + 1);
      const b = Math.floor(line / bs);
      const blk = this.cache.get(b);
      if (blk) {
        outLines.push(blk[line - b * bs] ?? "");
      } else {
        allPresent = false;
        outLines.push("");
      }
    }

    this.gutter.textContent = nums.join("\n");
    this.text.textContent = outLines.join("\n");
    this.lastRendered = allPresent ? { start, end } : null;
  }

  async fetchBlocks(firstBlock, lastBlock) {
    const gen = this.gen;
    const bs = VirtualViewer.BLOCK_SIZE;
    const blockCount = Math.min(3, lastBlock - firstBlock + 1);
    for (let b = firstBlock; b < firstBlock + blockCount; b++) {
      this.inFlight.add(b);
    }
    try {
      const slice = await call("GetLines", this.pane, firstBlock * bs, blockCount * bs);
      if (gen !== this.gen) return;
      if (slice && slice.count > 0) {
        const lines = slice.text === "" ? new Array(slice.count).fill("") : slice.text.split("\n");
        this.storeLines(slice.start, lines);
      }
      this.render(true);
    } finally {
      if (gen === this.gen) {
        for (let b = firstBlock; b < firstBlock + blockCount; b++) {
          this.inFlight.delete(b);
        }
      }
    }
  }
}

const inputViewer = new VirtualViewer($("input-viewer"), "input");
const outputViewer = new VirtualViewer($("output-viewer"), "output");

let warnings = [];
let warningCount = 0;
let warningsLogPath = "";
let loadedName = "";
let latest = 0;
let timer;

function setStatus(text) {
  status.textContent = text;
  status.title = text;
}

// show puts a conversion on screen. A view from a loaded file also replaces the input.
function show(v, fromFile = false) {
  if (fromFile) {
    loadedName = v.name;
    if (v.inputVirtual) {
      input.hidden = true;
      input.value = "";
      inputViewer.el.hidden = false;
      inputViewer.load(v.inputLines, v.input);
    } else {
      inputViewer.el.hidden = true;
      inputViewer.clear();
      input.hidden = false;
      input.value = v.input;
    }
  }

  if (v.yamlVirtual) {
    output.hidden = true;
    output.value = "";
    outputViewer.el.hidden = false;
    outputViewer.load(v.yamlLines, v.yaml);
  } else {
    outputViewer.el.hidden = true;
    outputViewer.clear();
    output.hidden = false;
    output.value = v.yaml;
  }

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
  warningsLogPath = v.warningsLogPath ?? "";
  warningsButton.textContent = `Warnings (${count(warningCount)})`;
  warningsButton.disabled = warningCount === 0;
  const hasOutput = v.yaml !== "" || v.yamlLines > 0;
  copyButton.disabled = saveButton.disabled = !hasOutput;
}

const empty = {
  input: "", inputVirtual: false, inputLines: 0, name: "",
  yaml: "", yamlVirtual: false, yamlLines: 0,
  format: "", summary: "", warnings: [], warningCount: 0, warningsLogPath: "", error: "",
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
  show(empty, true);
  input.focus();
});
copyButton.addEventListener("click", () => {
  call("CopyOutput").then(() => setStatus("Copied to clipboard."), fail("copy"));
});
saveButton.addEventListener("click", saveFile);

openWarningsLogButton.addEventListener("click", () => {
  call("OpenWarningsLog").catch(fail("open the warnings log"));
});
saveWarningsLogButton.addEventListener("click", () => {
  call("SaveWarningsLog").then((name) => {
    if (name) setStatus(`Saved ${name}`);
  }, fail("save the warnings log"));
});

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
  if (warningsLogPath) {
    warningsLogNote.textContent = `All of them are in ${warningsLogPath}`;
    openWarningsLogButton.hidden = false;
  } else {
    warningsLogNote.textContent = "";
    openWarningsLogButton.hidden = true;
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
Events.On("drag", (e) => document.body.classList.toggle("file-drop-target-active", e.data));
call("Ready");
