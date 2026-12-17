//! What the window does: converting, and showing large files a screenful at a time. Small files
//! are kept in memory, and big ones on disk, so a huge file needs little memory.

use std::fs::File;
use std::io::{self, Cursor, Read, Seek, SeekFrom};
use std::path::{Path, PathBuf};

use serde::Serialize;

use crate::convert::{self, Format, Options, Report, WarningLog};

/// The largest file shown in an editable text box. Bigger ones are shown in the line viewer,
/// which only asks for the lines on screen.
const EDITABLE_LIMIT: u64 = 256 << 10;
/// How many lines a View carries for the line viewer, so the first screen needs no extra request.
const INITIAL_LINES: usize = 256;
/// The most lines one GetLines call returns.
const MAX_LINES_PER_REQUEST: usize = 1000;
/// How many warnings the Warnings dialog lists. The rest go to a log file.
const MAX_SHOWN_WARNINGS: usize = 500;

/// A text in memory, or in a file with an index of its lines.
enum Text {
    Memory(Vec<u8>),
    File { path: PathBuf, index: LineIndex, temp: bool },
}

impl Default for Text {
    fn default() -> Self {
        Text::Memory(Vec::new())
    }
}

impl Drop for Text {
    fn drop(&mut self) {
        if let Text::File { path, temp: true, .. } = self {
            let _ = std::fs::remove_file(path);
        }
    }
}

impl Text {
    fn index(&self) -> Option<&LineIndex> {
        match self {
            Text::File { index, .. } => Some(index),
            Text::Memory(_) => None,
        }
    }

    /// The whole text.
    fn read(&self) -> io::Result<Vec<u8>> {
        match self {
            Text::Memory(b) => Ok(b.clone()),
            Text::File { path, .. } => std::fs::read(path),
        }
    }

    fn lines(&self, start: usize, count: usize) -> io::Result<(usize, usize, String)> {
        match self {
            Text::File { path, index, .. } => index.slice(&mut File::open(path)?, start, count),
            Text::Memory(b) => LineIndex::new(&mut &b[..])?.slice(&mut Cursor::new(b), start, count),
        }
    }
}

#[derive(Default)]
pub struct Service {
    input: Text,
    pub name: String,
    opts: Options,
    output: Text,
    report: Option<Report>,
    warnings_log: Option<PathBuf>,
}

/// What the window shows after a conversion.
#[derive(Serialize, Default)]
#[serde(rename_all = "camelCase")]
pub struct View {
    input: String,
    input_virtual: bool,
    input_lines: usize,
    name: String,
    yaml: String,
    yaml_virtual: bool,
    yaml_lines: usize,
    format: String,
    summary: String,
    warnings: Vec<String>,
    warning_count: usize,
    warnings_log_path: String,
    error: String,
}

/// A range of lines for the line viewer.
#[derive(Serialize)]
pub struct LineSlice {
    start: usize,
    count: usize,
    text: String,
}

impl Service {
    /// Converts text typed or pasted into the input box.
    pub fn convert_text(&mut self, text: String, opts: Options) -> View {
        (self.input, self.name, self.opts) = (Text::Memory(text.into_bytes()), String::new(), opts);
        self.convert()
    }

    /// Converts the current input again with different options.
    pub fn set_options(&mut self, opts: Options) -> View {
        self.opts = opts;
        let mut v = self.convert();
        v.name = self.name.clone();
        if let Some(idx) = self.input.index() {
            (v.input_virtual, v.input_lines) = (true, idx.lines);
        }
        v
    }

    /// Opens a ban file and converts it. A big one stays on disk.
    pub fn load(&mut self, path: &Path) -> Result<View, String> {
        let size = std::fs::metadata(path).map_err(|e| e.to_string())?.len();
        self.name = path.file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_default();
        self.input = if size > EDITABLE_LIMIT {
            let index = LineIndex::new(&mut File::open(path).map_err(|e| e.to_string())?).map_err(|e| e.to_string())?;
            Text::File { path: path.into(), index, temp: false }
        } else {
            Text::Memory(std::fs::read(path).map_err(|e| e.to_string())?)
        };
        let mut v = self.convert();
        v.name = self.name.clone();
        match &self.input {
            Text::File { index, .. } => {
                (v.input_virtual, v.input_lines) = (true, index.lines);
                v.input = self.input.lines(0, INITIAL_LINES).map_err(|e| e.to_string())?.2;
            }
            Text::Memory(b) => v.input = String::from_utf8_lossy(b).into_owned(),
        }
        Ok(v)
    }

    pub fn clear(&mut self) {
        *self = Service::default();
    }

    pub fn get_lines(&self, pane: &str, start: usize, count: usize) -> LineSlice {
        let text = if pane == "input" { &self.input } else { &self.output };
        let (start, count, text) = match text.index() {
            Some(_) => text.lines(start, count.min(MAX_LINES_PER_REQUEST)).unwrap_or_default(),
            None => (0, 0, String::new()),
        };
        LineSlice { start, count, text }
    }

    /// The converted file.
    pub fn output(&self) -> io::Result<Vec<u8>> {
        self.output.read()
    }

    /// Saves the converted file at path.
    pub fn save_output(&self, path: &Path) -> io::Result<()> {
        match &self.output {
            Text::Memory(b) => std::fs::write(path, b),
            Text::File { path: from, .. } => std::fs::copy(from, path).map(|_| ()),
        }
    }

    pub fn has_output(&self) -> bool {
        match &self.output {
            Text::Memory(b) => !b.is_empty(),
            Text::File { .. } => true,
        }
    }

    /// The warnings log, writing one if there isn't one yet.
    pub fn warnings_log(&mut self) -> Result<Option<PathBuf>, String> {
        let Some(report) = self.report.as_ref().filter(|r| r.warning_count > 0) else { return Ok(None) };
        if self.warnings_log.is_none() {
            let path = temp_dir().join(convert::warnings_log_name(&self.name));
            std::fs::create_dir_all(temp_dir()).and_then(|_| convert::write_warnings_log(&path, report)).map_err(|e| e.to_string())?;
            self.warnings_log = Some(path);
        }
        Ok(self.warnings_log.clone())
    }

    fn convert(&mut self) -> View {
        (self.output, self.report, self.warnings_log) = (Text::default(), None, None);
        match self.try_convert() {
            Ok(v) => v,
            Err(error) => View { error, ..View::default() },
        }
    }

    fn try_convert(&mut self) -> Result<View, String> {
        let mut log = Some(WarningLog::new(temp_dir().join(convert::warnings_log_name(&self.name)), MAX_SHOWN_WARNINGS));
        let report = match &self.input {
            Text::Memory(b) if b.trim_ascii().is_empty() => return Ok(View::default()),
            Text::Memory(b) => {
                let mut out = Vec::new();
                let r = convert::convert(&mut Cursor::new(b), &mut out, &self.opts, MAX_SHOWN_WARNINGS, &mut log)?;
                self.output = Text::Memory(out);
                r
            }
            Text::File { path, .. } => {
                // A big file is converted to a temporary file, unless it turns out to be small.
                std::fs::create_dir_all(temp_dir()).map_err(|e| e.to_string())?;
                static N: std::sync::atomic::AtomicU32 = std::sync::atomic::AtomicU32::new(0);
                let n = N.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                let tmp = temp_dir().join(format!("output-{}-{n}.yml", std::process::id()));
                let mut out = File::options().read(true).write(true).create(true).truncate(true).open(&tmp).map_err(|e| e.to_string())?;
                let r = convert::convert(&mut File::open(path).map_err(|e| e.to_string())?, &mut out, &self.opts, MAX_SHOWN_WARNINGS, &mut log);
                let r = r.inspect_err(|_| drop(std::fs::remove_file(&tmp)))?;
                out.rewind().map_err(|e| e.to_string())?;
                if out.metadata().map_err(|e| e.to_string())?.len() <= EDITABLE_LIMIT {
                    let mut b = Vec::new();
                    out.read_to_end(&mut b).map_err(|e| e.to_string())?;
                    let _ = std::fs::remove_file(&tmp);
                    self.output = Text::Memory(b);
                } else {
                    let index = LineIndex::new(&mut out).map_err(|e| e.to_string())?;
                    self.output = Text::File { path: tmp, index, temp: true };
                }
                r
            }
        };
        self.warnings_log = log.and_then(|l| l.finish(&report).ok().flatten());
        let mut v = View {
            summary: format!("Converted {}", report.stats.summary()),
            warnings: report.warnings.iter().map(ToString::to_string).collect(),
            warning_count: report.warning_count,
            warnings_log_path: self.warnings_log.as_ref().map(|p| p.display().to_string()).unwrap_or_default(),
            format: if report.format == Format::Unknown { String::new() } else { report.format.name().into() },
            ..View::default()
        };
        if report.stats.skipped_expired > 0 {
            v.summary += &format!(", skipped {}", convert::plural(report.stats.skipped_expired, "expired ban", "expired bans"));
        }
        match &self.output {
            Text::File { index, .. } => {
                (v.yaml_virtual, v.yaml_lines) = (true, index.lines);
                v.yaml = self.output.lines(0, INITIAL_LINES).map_err(|e| e.to_string())?.2;
            }
            Text::Memory(b) => v.yaml = String::from_utf8_lossy(b).into_owned(),
        }
        self.report = Some(report);
        Ok(v)
    }
}

fn temp_dir() -> PathBuf {
    std::env::temp_dir().join("IBConverter")
}

/// Where every 64th line of a big text starts, to find any line quickly. A million lines take
/// about 125 KB.
struct LineIndex {
    checkpoints: Vec<u64>,
    lines: usize,
}

const BLOCK: usize = 64;

impl LineIndex {
    fn new(src: &mut impl Read) -> io::Result<LineIndex> {
        let (mut checkpoints, mut lines, mut offset, mut last) = (vec![0], 0, 0u64, b'\n');
        let mut buf = vec![0; 256 << 10];
        loop {
            let n = src.read(&mut buf)?;
            if n == 0 {
                break;
            }
            for nl in memchr::memchr_iter(b'\n', &buf[..n]) {
                lines += 1;
                if lines % BLOCK == 0 {
                    checkpoints.push(offset + nl as u64 + 1);
                }
            }
            (offset, last) = (offset + n as u64, buf[n - 1]);
        }
        // A final newline ends the last line rather than starting an empty one.
        if checkpoints.last() == Some(&offset) && offset > 0 {
            checkpoints.pop();
        }
        let lines = if last == b'\n' { lines.max(1) } else { lines + 1 };
        Ok(LineIndex { checkpoints, lines })
    }

    /// Up to count lines from start, joined by \n, with the start and count it used.
    fn slice(&self, src: &mut (impl Read + Seek), start: usize, count: usize) -> io::Result<(usize, usize, String)> {
        if start >= self.lines || count == 0 {
            return Ok((start.min(self.lines), 0, String::new()));
        }
        let count = count.min(self.lines - start);
        let block = (start / BLOCK).min(self.checkpoints.len() - 1);
        src.seek(SeekFrom::Start(self.checkpoints[block]))?;
        // Read until the lines wanted have all arrived.
        let (skip, mut data, mut newlines) = (start - block * BLOCK, Vec::new(), 0);
        let mut chunk = vec![0; 64 << 10];
        while newlines < skip + count {
            let n = src.read(&mut chunk)?;
            if n == 0 {
                break;
            }
            newlines += memchr::memchr_iter(b'\n', &chunk[..n]).count();
            data.extend_from_slice(&chunk[..n]);
        }
        let mut lines = memchr::memchr_iter(b'\n', &data).map(|i| i + 1);
        let from = if skip == 0 { 0 } else { lines.nth(skip - 1).unwrap_or(data.len()) };
        let to = lines.nth(count - 1).unwrap_or(data.len());
        let text = String::from_utf8_lossy(&data[from..to]);
        let text = text.strip_suffix('\n').unwrap_or(&text);
        Ok((start, count, text.strip_suffix('\r').unwrap_or(text).replace("\r\n", "\n")))
    }
}
