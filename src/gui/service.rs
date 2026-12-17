//! What the window does: converting, and showing large files a screenful at a time.

use std::path::{Path, PathBuf};

use serde::Serialize;

use crate::convert::{self, Format, Options, Report, WarningLog};

/// The largest file shown in an editable text box. Bigger ones are shown in the line viewer,
/// which only asks for the lines on screen.
const EDITABLE_LIMIT: usize = 256 << 10;
/// How many lines a View carries for the line viewer, so the first screen needs no extra request.
const INITIAL_LINES: usize = 256;
/// The most lines one GetLines call returns.
const MAX_LINES_PER_REQUEST: usize = 1000;
/// How many warnings the Warnings dialog lists. The rest go to a log file.
const MAX_SHOWN_WARNINGS: usize = 500;

#[derive(Default)]
pub struct Service {
    input: Vec<u8>,
    input_index: Option<LineIndex>,
    pub name: String,
    opts: Options,
    output: Vec<u8>,
    output_index: Option<LineIndex>,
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
        (self.input, self.input_index, self.name, self.opts) = (text.into_bytes(), None, String::new(), opts);
        self.convert()
    }

    /// Converts the current input again with different options.
    pub fn set_options(&mut self, opts: Options) -> View {
        self.opts = opts;
        let mut v = self.convert();
        v.name = self.name.clone();
        if let Some(idx) = &self.input_index {
            (v.input_virtual, v.input_lines) = (true, idx.lines);
        }
        v
    }

    /// Opens a ban file and converts it.
    pub fn load(&mut self, path: &Path) -> Result<View, String> {
        let data = std::fs::read(path).map_err(|e| e.to_string())?;
        self.name = path.file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_default();
        self.input_index = (data.len() > EDITABLE_LIMIT).then(|| LineIndex::new(&data));
        self.input = data;
        let mut v = self.convert();
        v.name = self.name.clone();
        match &self.input_index {
            Some(idx) => (v.input_virtual, v.input_lines, v.input) = (true, idx.lines, idx.slice(&self.input, 0, INITIAL_LINES).2),
            None => v.input = String::from_utf8_lossy(&self.input).into_owned(),
        }
        Ok(v)
    }

    pub fn clear(&mut self) {
        *self = Service::default();
    }

    pub fn get_lines(&self, pane: &str, start: usize, count: usize) -> LineSlice {
        let (data, idx) = match pane {
            "input" => (&self.input, &self.input_index),
            _ => (&self.output, &self.output_index),
        };
        let (start, count, text) = idx.as_ref().map_or((0, 0, String::new()), |i| i.slice(data, start, count.min(MAX_LINES_PER_REQUEST)));
        LineSlice { start, count, text }
    }

    pub fn output(&self) -> &[u8] {
        &self.output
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
        (self.output, self.output_index, self.report, self.warnings_log) = (Vec::new(), None, None, None);
        if self.input.trim_ascii().is_empty() {
            return View::default();
        }
        let mut log = WarningLog::new(temp_dir().join(convert::warnings_log_name(&self.name)), MAX_SHOWN_WARNINGS);
        let res = convert::convert(&self.input, &mut self.output, &self.opts, MAX_SHOWN_WARNINGS, &mut |w| {
            log.write(w);
            Ok(())
        });
        let report = match res {
            Ok(r) => r,
            Err(e) => return View { error: e, ..View::default() },
        };
        self.warnings_log = log.finish(&report).ok().flatten();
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
        if self.output.len() > EDITABLE_LIMIT {
            let idx = LineIndex::new(&self.output);
            (v.yaml_virtual, v.yaml_lines, v.yaml) = (true, idx.lines, idx.slice(&self.output, 0, INITIAL_LINES).2);
            self.output_index = Some(idx);
        } else {
            v.yaml = String::from_utf8_lossy(&self.output).into_owned();
        }
        self.report = Some(report);
        v
    }
}

fn temp_dir() -> PathBuf {
    std::env::temp_dir().join("IBConverter")
}

/// Where every 64th line of a big text starts, to find any line quickly.
struct LineIndex {
    checkpoints: Vec<usize>,
    lines: usize,
}

const BLOCK: usize = 64;

impl LineIndex {
    fn new(data: &[u8]) -> LineIndex {
        let mut checkpoints = vec![0];
        let mut lines = 0;
        for nl in memchr::memchr_iter(b'\n', data) {
            lines += 1;
            if lines % BLOCK == 0 && nl + 1 < data.len() {
                checkpoints.push(nl + 1);
            }
        }
        // A final newline ends the last line rather than starting an empty one.
        let lines = if data.last() == Some(&b'\n') { lines.max(1) } else { lines + 1 };
        LineIndex { checkpoints, lines }
    }

    /// Up to count lines from start, joined by \n, with the start and count it used.
    fn slice(&self, data: &[u8], start: usize, count: usize) -> (usize, usize, String) {
        if start >= self.lines || count == 0 {
            return (start.min(self.lines), 0, String::new());
        }
        let count = count.min(self.lines - start);
        let block = (start / BLOCK).min(self.checkpoints.len() - 1);
        let mut lines = memchr::memchr_iter(b'\n', &data[self.checkpoints[block]..]).map(|i| self.checkpoints[block] + i + 1);
        let skip = start - block * BLOCK;
        let from = if skip == 0 { self.checkpoints[block] } else { lines.nth(skip - 1).unwrap_or(data.len()) };
        let to = lines.nth(count - 1).unwrap_or(data.len());
        let text = String::from_utf8_lossy(&data[from..to]);
        let text = text.strip_suffix('\n').unwrap_or(&text);
        (start, count, text.strip_suffix('\r').unwrap_or(text).replace("\r\n", "\n"))
    }
}
