//! Converting TotalFreedomMod ban files to Plex's indefbans.yml.

mod normalize;
mod parse;
mod render;

use std::borrow::Cow;
use std::fs::File;
use std::io::{self, BufWriter, Write};
use std::path::{Path, PathBuf};
use std::time::{SystemTime, UNIX_EPOCH};

use rayon::prelude::*;
use rustc_hash::FxHashSet;

use normalize::{eq_fold, is_ip, normalize_ip, normalize_uuid, quote, sanitize_label, truncate_chars, MAX_LABEL_LEN};
use parse::{full_yaml, json_items, Ban, Detector, Node, Raw, Reader};

/// How to convert.
#[derive(Clone, Copy, Default, Debug, serde::Deserialize)]
#[serde(rename_all = "PascalCase", default)]
pub struct Options {
    /// Label entries 0, 1, 2, ... instead of by username.
    pub numeric_labels: bool,
    /// Keep bans whose expiry date has already passed.
    pub include_expired: bool,
    /// Keep IPs that Plex's BanIpRange would reject.
    pub keep_invalid_ips: bool,
    /// Leave out the comment block Plex puts at the top of indefbans.yml.
    pub no_header: bool,
}

/// Something the conversion changed or skipped. entry names the ban it's about.
#[derive(Clone, Debug, PartialEq)]
pub struct Warning {
    pub entry: String,
    pub message: String,
}

impl Warning {
    fn new(entry: impl Into<String>, message: impl Into<String>) -> Self {
        Warning { entry: entry.into(), message: message.into() }
    }
}

impl std::fmt::Display for Warning {
    fn fmt(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
        write!(f, "[{}] {}", self.entry, self.message)
    }
}

/// How many of each thing were converted.
#[derive(Clone, Copy, Default, Debug)]
pub struct Stats {
    pub entries: usize,
    pub usernames: usize,
    pub uuids: usize,
    pub ips: usize,
    pub skipped_expired: usize,
}

impl Stats {
    /// Like "3 entries (2 usernames, 1 UUID, 4 IPs)".
    pub fn summary(&self) -> String {
        format!(
            "{} ({}, {}, {})",
            plural(self.entries, "entry", "entries"),
            plural(self.usernames, "username", "usernames"),
            plural(self.uuids, "UUID", "UUIDs"),
            plural(self.ips, "IP", "IPs")
        )
    }
}

/// Like "1 entry" or "12,500 entries".
pub fn plural(n: usize, singular: &str, plural: &str) -> String {
    if n == 1 { format!("1 {singular}") } else { format!("{} {plural}", count(n)) }
}

/// Like "12,500".
pub fn count(n: usize) -> String {
    let s = n.to_string();
    let mut out = String::new();
    for (i, c) in s.chars().enumerate() {
        if i > 0 && (s.len() - i).is_multiple_of(3) {
            out.push(',');
        }
        out.push(c);
    }
    out
}

/// The kind of ban file that was converted.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Format {
    Unknown,
    Tfm45PermbansYaml,
    TotalFreedomMcYaml,
    AtlasMediaGroupYaml,
    TFreedomOrgPermbansJson,
    MixedYaml,
    PlexYaml,
}

impl Format {
    pub fn name(self) -> &'static str {
        match self {
            Format::Unknown => "Unknown",
            Format::Tfm45PermbansYaml => "TotalFreedomMod 2.x-5.x YAML (permban.yml / permbans.yml)",
            Format::TotalFreedomMcYaml => "TotalFreedomMC YAML (indefinitebans.yml)",
            Format::AtlasMediaGroupYaml => "AtlasMediaGroup YAML (indefinitebans.yml)",
            Format::TFreedomOrgPermbansJson => "tfreedomorg JSON (permbans.json)",
            Format::MixedYaml => "Mixed TotalFreedomMod YAML",
            Format::PlexYaml => "Plex YAML (indefbans.yml)",
        }
    }

    fn detect(d: Detector) -> Format {
        match () {
            _ if d.json => Format::TFreedomOrgPermbansJson,
            _ if d.plex_fields && !d.list_entry => Format::PlexYaml,
            _ if d.list_entry && d.map_entry => Format::MixedYaml,
            _ if d.expiry => Format::AtlasMediaGroupYaml,
            _ if d.map_entry => Format::TotalFreedomMcYaml,
            _ if d.list_entry => Format::Tfm45PermbansYaml,
            _ => Format::Unknown,
        }
    }
}

/// What a conversion did.
#[derive(Clone, Debug)]
pub struct Report {
    pub format: Format,
    pub stats: Stats,
    /// The first warnings, up to the max_warnings given to convert.
    pub warnings: Vec<Warning>,
    pub warning_count: usize,
}

/// Converts the ban file in input and writes Plex's indefbans.yml to out. Every warning goes to
/// on_warning in order, and the first max_warnings are also kept in the report.
pub fn convert(
    input: &[u8],
    out: &mut dyn Write,
    opts: &Options,
    max_warnings: usize,
    on_warning: &mut (dyn FnMut(&Warning) -> io::Result<()> + Send),
) -> Result<Report, String> {
    let input = input.strip_prefix(b"\xEF\xBB\xBF").unwrap_or(input);
    let text = utf8(input);
    let (det, parts) = read(&text)?;
    let prep = Prep { det, opts: *opts, now: SystemTime::now().duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs() as i64) };
    let mut c = Converter {
        opts: *opts,
        labels: FxHashSet::with_capacity_and_hasher(if opts.numeric_labels { 0 } else { parts.iter().map(Vec::len).sum() }, Default::default()),
        report: Report { format: Format::detect(det), stats: Stats::default(), warnings: Vec::new(), warning_count: 0 },
        max_warnings,
        on_warning,
    };
    let w = |e: io::Error| format!("couldn't write the output: {e}");
    let mut wrote_header = opts.no_header;

    // A batch of parts at a time: each is checked in parallel, then given labels in order while
    // the next batch is checked, then written.
    let batch_size = 4 * rayon::current_num_threads();
    let mut parts = parts.into_iter();
    let mut chunks = prep.batch(parts.by_ref().take(batch_size).collect());
    while !chunks.is_empty() {
        let (starts, next) = rayon::join(|| c.claim(&mut chunks), || prep.batch(parts.by_ref().take(batch_size).collect()));
        let starts = starts.map_err(w)?;
        let rendered: Vec<String> = chunks.into_par_iter().zip(starts).map(|(items, start)| Converter::render(items, start, opts.numeric_labels)).collect();
        for r in rendered.iter().filter(|r| !r.is_empty()) {
            if !wrote_header {
                writeln!(out, "{}", render::PLEX_HEADER).map_err(w)?;
                wrote_header = true;
            }
            out.write_all(r.as_bytes()).map_err(w)?;
        }
        chunks = next;
    }
    if !wrote_header {
        out.write_all(render::PLEX_HEADER.as_bytes()).map_err(w)?;
    }
    out.flush().map_err(w)?;
    Ok(c.report)
}

/// Reads input as UTF-8, checking it in parallel, and replacing anything that isn't valid.
fn utf8(input: &[u8]) -> Cow<'_, str> {
    // Cut at the start of a character, every megabyte or so.
    let mut cuts = vec![0];
    while let Some(&last) = cuts.last() {
        let mut at = (last + (1 << 20)).min(input.len());
        while at < input.len() && input[at] & 0xC0 == 0x80 {
            at += 1;
        }
        cuts.push(at);
        if at == input.len() {
            break;
        }
    }
    if cuts.par_windows(2).all(|w| std::str::from_utf8(&input[w[0]..w[1]]).is_ok()) {
        // SAFETY: every piece is valid UTF-8, and they're cut between characters.
        Cow::Borrowed(unsafe { std::str::from_utf8_unchecked(input) })
    } else {
        String::from_utf8_lossy(input)
    }
}

/// Reads text into bans, in parts that were read in parallel.
fn read(text: &str) -> Result<(Detector, Vec<Vec<Raw<'_>>>), String> {
    let first = text.trim_start().as_bytes().first().copied();
    let json = matches!(first, Some(b'{' | b'[')).then(|| json_items(text)).flatten();
    let is_json = json.is_some();
    let parsed: Option<Vec<Reader>> = match json {
        Some((is_array, items)) => {
            let size = items.len().div_ceil(rayon::current_num_threads() * 8).max(512);
            items
                .par_chunks(size)
                .enumerate()
                .map(|(n, chunk)| {
                    let mut r = Reader::new(true, chunk.len());
                    r.det.json_object |= is_array;
                    for (i, item) in chunk.iter().enumerate() {
                        let node: Node = serde_json::from_str(item.value).ok()?;
                        match &item.key {
                            Some((k, at)) if k.trim().is_empty() => r.entry(k.clone(), 1 + memchr::memchr_iter(b'\n', &text.as_bytes()[..*at]).count(), node),
                            Some((k, _)) => r.entry(k.clone(), 0, node),
                            None => r.list_item(n * size + i + 1, node),
                        }
                    }
                    Some(r)
                })
                .collect()
        }
        None => yaml_parts(text).and_then(|parts| {
            parts
                .into_par_iter()
                .map(|(part, line)| {
                    let mut r = Reader::new(false, part.len() / 100);
                    let node = match parse::fast_yaml(part, line) {
                        Some(n) => n,
                        None => full_yaml(part, line).ok().filter(|n| matches!(n, Node::Map(_) | Node::Null))?,
                    };
                    r.root(node).ok()?;
                    r.out.shrink_to_fit();
                    Some(r)
                })
                .collect()
        }),
    };
    let readers = match parsed {
        Some(r) if r.is_empty() => vec![Reader::new(is_json, 0)],
        Some(r) => r,
        None => {
            // Something unusual: read the whole file with the full YAML parser.
            let json = serde_json::from_str::<serde::de::IgnoredAny>(text).is_ok();
            let node = full_yaml(text, 1).map_err(|e| format!("couldn't read the file as YAML or JSON: {e}"))?;
            let mut r = Reader::new(json, 0);
            r.root(node)?;
            vec![r]
        }
    };
    let det = readers.iter().fold(Detector { json: readers.first().is_some_and(|r| r.det.json), ..Default::default() }, |d, r| d.merge(r.det));
    Ok((det, readers.into_iter().map(|r| r.out).collect()))
}

/// Cuts block-style YAML into parts at top-level keys, each with its first line number, so they
/// can be read in parallel. It returns None for YAML that can't be cut up that way.
fn yaml_parts(text: &str) -> Option<Vec<(&str, usize)>> {
    let size = (text.len() / (rayon::current_num_threads() * 16)).clamp(16 << 10, 1 << 20);
    let b = text.as_bytes();
    let (mut parts, mut start, mut start_line, mut pos, mut line) = (Vec::new(), 0, 1, 0, 1);
    while pos < b.len() {
        match b[pos] {
            b'-' | b'.' | b'%' | b'?' | b'{' | b'}' | b'[' | b']' | b'&' | b'*' | b'!' | b'|' | b'>' => return None,
            b' ' | b'\t' | b'#' | b'\r' | b'\n' => {}
            _ if pos - start >= size => {
                parts.push((&text[start..pos], start_line));
                (start, start_line) = (pos, line);
            }
            _ => {}
        }
        pos = memchr::memchr(b'\n', &b[pos..]).map_or(b.len(), |i| pos + i + 1);
        line += 1;
    }
    parts.push((&text[start..], start_line));
    Some(parts)
}

/// A ban checked and cleaned up for Plex.
struct Item<'a> {
    name: Cow<'a, str>,
    warnings: Vec<Warning>,
    entry: Option<Entry<'a>>,
    expired: bool,
}

struct Entry<'a> {
    candidate: Cow<'a, str>,
    label: Cow<'a, str>,
    hash: u128,
    reason: Cow<'a, str>,
    message: Cow<'a, str>,
    users: Vec<Cow<'a, str>>,
    uuids: Vec<Cow<'a, str>>,
    ips: Vec<Cow<'a, str>>,
}

/// Checks and cleans up bans, in parallel.
struct Prep {
    det: Detector,
    opts: Options,
    now: i64,
}

/// Gives bans their labels and passes on warnings, in order.
struct Converter<'w> {
    opts: Options,
    labels: FxHashSet<u128>,
    report: Report,
    max_warnings: usize,
    on_warning: &'w mut (dyn FnMut(&Warning) -> io::Result<()> + Send),
}

impl Prep {
    fn batch<'a>(&self, parts: Vec<Vec<Raw<'a>>>) -> Vec<Vec<Item<'a>>> {
        parts.into_par_iter().map(|raws| raws.into_iter().map(|r| self.prepare(r)).collect()).collect()
    }

    fn prepare<'a>(&self, raw: Raw<'a>) -> Item<'a> {
        let ban: Ban<'a> = match raw {
            Raw::Ban(b) => b,
            Raw::Skipped(w) => return Item { name: Cow::Borrowed(""), warnings: vec![w], entry: None, expired: false },
        };
        let key = ban.key;
        // Whether a ban's key is its username depends on the format.
        let (mut key_ip, mut key_uuid, mut applied) = (None, None, None);
        if ban.key_may_name && !self.det.plex_fields {
            if self.det.json && is_ip(&key) {
                key_ip = Some(key.clone());
            } else if self.det.json && normalize_uuid(&key).is_some() {
                key_uuid = Some(key.clone());
            } else if !ban.null_username {
                applied = Some(key.clone()).filter(|k| !k.is_empty());
            }
        }
        let name = [Some(&key).filter(|k| !k.is_empty()), applied.as_ref(), ban.users.first(), key_uuid.as_ref(), ban.uuids.first(), key_ip.as_ref(), ban.ips.first()]
            .into_iter()
            .flatten()
            .next()
            .cloned()
            .unwrap_or(Cow::Borrowed("(unnamed)"));
        let mut item = Item { warnings: ban.warnings, entry: None, name, expired: false };
        let warn = |item: &mut Item, msg: String| item.warnings.push(Warning::new(item.name.to_string(), msg));

        if let Some(e) = ban.expiry {
            let date = e.date();
            if e.unix < self.now && !self.opts.include_expired {
                warn(&mut item, format!("skipped because it expired on {date}"));
                item.expired = true;
                return item;
            }
            warn(&mut item, if e.unix < self.now {
                format!("kept even though it expired on {date}")
            } else {
                format!("was set to expire on {date}, but Plex indefinite bans don't expire, so it's now permanent")
            });
        }

        let user0 = ban.users.first().cloned();
        let first_user = user0.clone().filter(|_| ban.users.len() == 1);
        let mut users = applied.clone().map_or(ban.users, |a| vec![a]);
        dedup(&mut users, true);
        let uuid0 = ban.uuids.first().cloned();
        let mut uuids = ban.uuids;
        if let Some(k) = &key_uuid {
            uuids.insert(0, k.clone());
        }
        let mut uuids: Vec<Cow<str>> = uuids
            .into_iter()
            .filter_map(|raw| match normalize_uuid(&raw) {
                Some(u) => Some(rebase(&raw, u)),
                None => {
                    warn(&mut item, format!("skipped invalid UUID {}", quote(&raw)));
                    None
                }
            })
            .collect();
        let mut ips = ban.ips;
        if let Some(k) = &key_ip {
            ips.insert(0, k.clone());
        }
        let mut ips: Vec<Cow<str>> = ips
            .into_iter()
            .filter_map(|raw| {
                let trimmed = raw.trim();
                match normalize_ip(trimmed) {
                    Some((ip, changed)) => {
                        if changed {
                            warn(&mut item, format!("changed IP {} to {} so Plex accepts it", quote(trimmed), quote(&ip)));
                        }
                        Some(rebase(&raw, ip))
                    }
                    None if trimmed.is_empty() => None,
                    None if self.opts.keep_invalid_ips => {
                        warn(&mut item, format!("kept invalid IP {} (Plex will skip it and log a warning)", quote(trimmed)));
                        Some(rebase(&raw, Cow::Borrowed(trimmed)))
                    }
                    None => {
                        warn(&mut item, format!("skipped IP {} because Plex can't read it", quote(trimmed)));
                        None
                    }
                }
            })
            .collect();
        dedup(&mut uuids, false);
        dedup(&mut ips, false);
        if users.is_empty() && uuids.is_empty() && ips.is_empty() {
            warn(&mut item, "skipped because it has no username, UUID, or valid IP".into());
            return item;
        }

        let candidate = if self.opts.numeric_labels {
            Cow::Borrowed("")
        } else if let Some(a) = applied.filter(|a| eq_fold(&key, a)) {
            a
        } else if let Some(u) = first_user.filter(|u| eq_fold(&key, u)) {
            u
        } else {
            [Some(&key).filter(|k| !k.is_empty()), user0.as_ref(), key_uuid.as_ref(), uuid0.as_ref()]
                .into_iter()
                .flatten()
                .next()
                .cloned()
                .unwrap_or(Cow::Borrowed("ban"))
        };
        let label = match sanitize_label(&candidate) {
            Cow::Borrowed(_) => candidate.clone(),
            Cow::Owned(o) => Cow::Owned(o),
        };
        let hash = fingerprint(&label);
        item.entry = Some(Entry { candidate, label, hash, reason: ban.reason, message: ban.message, users, uuids, ips });
        item
    }
}

impl Converter<'_> {
    /// Gives each entry a unique label and passes on warnings, in order. It returns the index of
    /// each chunk's first entry.
    fn claim(&mut self, chunks: &mut [Vec<Item>]) -> io::Result<Vec<usize>> {
        let mut starts = Vec::with_capacity(chunks.len());
        for chunk in chunks {
            starts.push(self.report.stats.entries);
            for item in chunk {
                self.report.stats.skipped_expired += usize::from(item.expired);
                for w in &item.warnings {
                    self.warn(w)?;
                }
                let Some(e) = &mut item.entry else { continue };
                if !self.opts.numeric_labels {
                    if !self.labels.insert(e.hash) {
                        e.label = Cow::Owned((2..).map(|i| format!("{}-{i}", truncate_chars(&e.label, MAX_LABEL_LEN - 1 - count_digits(i)))).find(|l| self.labels.insert(fingerprint(l))).unwrap());
                    }
                    if e.label != e.candidate && !eq_fold(&e.label, &e.candidate) {
                        let msg = format!("renamed label {} to {} so Plex accepts it", quote(&e.candidate), quote(&e.label));
                        self.warn(&Warning::new(item.name.to_string(), msg))?;
                    }
                }
                let s = &mut self.report.stats;
                s.entries += 1;
                s.usernames += e.users.len();
                s.uuids += e.uuids.len();
                s.ips += e.ips.len();
            }
        }
        Ok(starts)
    }

    fn warn(&mut self, w: &Warning) -> io::Result<()> {
        self.report.warning_count += 1;
        (self.on_warning)(w)?;
        if self.report.warnings.len() < self.max_warnings {
            self.report.warnings.push(w.clone());
        }
        Ok(())
    }

    fn render(items: Vec<Item>, mut index: usize, numeric: bool) -> String {
        let mut out = String::new();
        for e in items.iter().filter_map(|i| i.entry.as_ref()) {
            if index > 0 {
                out.push('\n');
            }
            let label = if numeric { Cow::Owned(index.to_string()) } else { Cow::Borrowed(&*e.label) };
            render::entry(&mut out, &label, &e.reason, &e.message, &e.users, &e.uuids, &e.ips);
            index += 1;
        }
        out
    }
}

/// A 128-bit hash of a label. Keeping these instead of the labels themselves saves memory and
/// time, and two labels are about as likely to share one as to be hit by a meteorite.
fn fingerprint(label: &str) -> u128 {
    use std::hash::BuildHasher;
    let h = |seed| foldhash::quality::FixedState::with_seed(seed).hash_one(label) as u128;
    h(0x1b87_3593) << 64 | h(0xcc9e_2d51)
}

fn count_digits(n: usize) -> usize {
    n.to_string().len()
}

/// Removes repeats, keeping the first of each. fold compares ignoring case.
fn dedup(items: &mut Vec<Cow<'_, str>>, fold: bool) {
    if items.len() > 32 {
        let mut seen = FxHashSet::default();
        items.retain(|i| seen.insert(if fold { i.to_lowercase() } else { i.to_string() }));
        return;
    }
    let mut i = 1;
    while i < items.len() {
        if items[..i].iter().any(|o| *o == items[i] || (fold && eq_fold(o, &items[i]))) {
            items.remove(i);
        } else {
            i += 1;
        }
    }
}

/// Turns a cleaned-up value that's part of orig into a borrow of the input, if orig is one.
fn rebase<'a>(orig: &Cow<'a, str>, v: Cow<'_, str>) -> Cow<'a, str> {
    match (orig, v) {
        (Cow::Borrowed(o), Cow::Borrowed(v)) => {
            let at = v.as_ptr() as usize - o.as_ptr() as usize;
            Cow::Borrowed(&o[at..at + v.len()])
        }
        (_, v) => Cow::Owned(v.into_owned()),
    }
}

// ---------------------------------------------------------------------------------------------
// Warning logs

/// Saves warnings to a log file once there are more than threshold of them (or from the first,
/// with a threshold of 0), so a file with millions of them never holds them all in memory.
pub struct WarningLog {
    path: PathBuf,
    threshold: usize,
    buffered: Vec<Warning>,
    file: Option<BufWriter<File>>,
    pub error: Option<io::Error>,
}

const LOG_TITLE: &str = "IBConverter warnings log\n";

impl WarningLog {
    pub fn new(path: PathBuf, threshold: usize) -> Self {
        WarningLog { path, threshold, buffered: Vec::new(), file: None, error: None }
    }

    pub fn write(&mut self, w: &Warning) {
        if self.error.is_some() {
            return;
        }
        if self.file.is_none() && self.buffered.len() < self.threshold {
            self.buffered.push(w.clone());
            return;
        }
        let res = (|| {
            if self.file.is_none() {
                if let Some(dir) = self.path.parent().filter(|d| !d.as_os_str().is_empty()) {
                    std::fs::create_dir_all(dir)?;
                }
                let mut f = BufWriter::with_capacity(64 << 10, File::create(&self.path)?);
                writeln!(f, "{LOG_TITLE}")?;
                for b in self.buffered.drain(..) {
                    writeln!(f, "{b}")?;
                }
                self.file = Some(f);
            }
            writeln!(self.file.as_mut().unwrap(), "{w}")
        })();
        if let Err(e) = res {
            self.error = Some(e);
            self.buffered.clear();
        }
    }

    /// Finishes the log with a summary, and returns its path if it was written.
    pub fn finish(mut self, r: &Report) -> io::Result<Option<PathBuf>> {
        if let Some(e) = self.error.take() {
            let _ = std::fs::remove_file(&self.path);
            return Err(e);
        }
        let Some(mut f) = self.file.take() else { return Ok(None) };
        write!(f, "\n---\n{}", summary_lines(r))?;
        f.into_inner().map_err(|e| e.into_error())?.sync_all().ok();
        Ok(Some(self.path.clone()))
    }
}

impl Drop for WarningLog {
    fn drop(&mut self) {
        if self.file.take().is_some() {
            let _ = std::fs::remove_file(&self.path); // a conversion that failed
        }
    }
}

fn summary_lines(r: &Report) -> String {
    let mut s = String::new();
    if r.format != Format::Unknown {
        s += &format!("Format: {}\n", r.format.name());
    }
    s += &format!("Converted: {}\n", r.stats.summary());
    if r.stats.skipped_expired > 0 {
        s += &format!("Skipped expired: {}\n", count(r.stats.skipped_expired));
    }
    s + &format!("Warnings: {}\n", count(r.warning_count))
}

/// Writes a log of the warnings kept in r, with a summary at the top.
#[cfg_attr(not(feature = "gui"), allow(dead_code))]
pub fn write_warnings_log(path: &Path, r: &Report) -> io::Result<()> {
    let mut f = BufWriter::new(File::create(path)?);
    writeln!(f, "{LOG_TITLE}{}", summary_lines(r))?;
    for w in &r.warnings {
        writeln!(f, "{w}")?;
    }
    f.flush()
}

/// The name for a warnings log next to a file, like "indefbans-warnings.log".
pub fn warnings_log_name(file: &str) -> String {
    let stem = Path::new(file).file_stem().and_then(|s| s.to_str()).unwrap_or("");
    if stem.is_empty() { "ibconverter-warnings.log".into() } else { format!("{stem}-warnings.log") }
}

#[cfg(test)]
mod tests;
