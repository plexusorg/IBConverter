//! Converting TotalFreedomMod ban files to Plex's indefbans.yml.

mod normalize;
mod parse;
mod render;
mod stream;

use std::borrow::Cow;
use std::fs::File;
use std::io::{self, BufWriter, Read, Seek, Write};
use std::path::{Path, PathBuf};
use std::time::{SystemTime, UNIX_EPOCH};

use rayon::prelude::*;
use rustc_hash::FxHashSet;

use normalize::{eq_fold, is_ip, normalize_ip, normalize_uuid, quote, sanitize_label, truncate_chars, MAX_LABEL_LEN};
use parse::{fast_yaml, full_yaml, json_key, Ban, Detector, Node, Raw, Reader, Span};
use stream::Input;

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

/// Where a ban file is read from: a file, or bytes in memory.
pub trait Source: Read + Seek + Send {}
impl<T: Read + Seek + Send> Source for T {}

/// Where the converted file goes.
pub trait Output: Write + Send {
    /// Empties it, so the conversion can start over. Returns false if it can't.
    fn restart(&mut self) -> io::Result<bool> {
        Ok(false)
    }
}

impl Output for Vec<u8> {
    fn restart(&mut self) -> io::Result<bool> {
        self.clear();
        Ok(true)
    }
}

impl Output for File {
    fn restart(&mut self) -> io::Result<bool> {
        self.set_len(0)?;
        self.rewind()?;
        Ok(true)
    }
}

impl Output for io::Stdout {}

/// Where warnings go, as they happen.
pub trait Warnings: Send {
    fn warn(&mut self, w: &Warning) -> io::Result<()>;
    /// Forgets the warnings so far, as the conversion starts over.
    fn restart(&mut self) {}
}

impl Warnings for Vec<Warning> {
    fn warn(&mut self, w: &Warning) -> io::Result<()> {
        self.push(w.clone());
        Ok(())
    }
    fn restart(&mut self) {
        self.clear();
    }
}

impl<T: Warnings> Warnings for Option<T> {
    fn warn(&mut self, w: &Warning) -> io::Result<()> {
        self.as_mut().map_or(Ok(()), |l| l.warn(w))
    }
    fn restart(&mut self) {
        if let Some(l) = self {
            l.restart();
        }
    }
}

/// Why a conversion stopped.
enum Error {
    /// The file has to be read whole, with the full YAML parser.
    Restart,
    Fail(String),
}

fn write_error(e: io::Error) -> Error {
    Error::Fail(format!("couldn't write the output: {e}"))
}

impl From<io::Error> for Error {
    fn from(e: io::Error) -> Self {
        Error::Fail(format!("couldn't read the file: {e}"))
    }
}

/// Converts the ban file in src and writes Plex's indefbans.yml to out. Every warning goes to
/// warnings in order, and the first max_warnings are also kept in the report.
///
/// It reads a batch of the file at a time, so a huge file needs little more memory than a small
/// one. A few unusual files have to be read whole, and then it starts out over.
pub fn convert(src: &mut dyn Source, out: &mut dyn Output, opts: &Options, max_warnings: usize, warnings: &mut dyn Warnings) -> Result<Report, String> {
    let mut c = Converter::new(*opts, max_warnings, warnings);
    let res = match c.stream(src, out) {
        Err(Error::Restart) => {
            let wrote = c.wrote;
            drop(c);
            if wrote && !out.restart().map_err(|e| format!("couldn't write the output: {e}"))? {
                return Err("couldn't read the file as YAML or JSON: it has to be read whole, so convert it to a file instead of stdout".into());
            }
            warnings.restart();
            c = Converter::new(*opts, max_warnings, warnings);
            c.whole(src, out)
        }
        res => res,
    };
    match res.and_then(|_| c.finish(out)) {
        Ok(()) => Ok(c.report),
        Err(Error::Fail(e)) => Err(e),
        Err(Error::Restart) => Err("couldn't read the file as YAML or JSON".into()),
    }
}

/// Reads the bans in each part of a batch, in parallel. It returns Restart if a part can't be
/// read on its own.
fn parse_batch<'a>(parts: &[stream::Part<'a>]) -> Result<Vec<Reader<'a>>, Error> {
    parts
        .par_iter()
        .map(|part| {
            let (text, line) = (part.text, part.first_line);
            if !part.json {
                let mut r = Reader::new(false, text.len() / 100);
                if fast_yaml(text, line, &mut r).is_none() {
                    r = Reader::new(false, 0);
                    r.root(full_yaml(text, line).ok().filter(|n| matches!(n, Node::Map(_) | Node::Null))?).ok()?;
                }
                return Some(r);
            }
            let mut r = Reader::new(true, part.items.len());
            for item in &part.items {
                let node: Node = serde_json::from_str(&text[item.value.clone()]).ok()?;
                match &item.key {
                    Some(k) => {
                        let key = json_key(&text[k.clone()])?;
                        let line = if key.trim().is_empty() { line + memchr::memchr_iter(b'\n', &text.as_bytes()[..k.start]).count() } else { 0 };
                        r.entry(key, line, node);
                    }
                    None => {
                        r.det.json_object = true;
                        r.list_item(item.index, node);
                    }
                }
            }
            Some(r)
        })
        .collect::<Option<Vec<_>>>()
        .ok_or(Error::Restart)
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
    hash: u64,
    reason: Cow<'a, str>,
    message: Cow<'a, str>,
    /// Where its lists are in its chunk's pool.
    users: Span,
    uuids: Span,
    ips: Span,
}

self_cell::self_cell!(
    /// A batch of the file, and its checked bans.
    struct Prepared {
        owner: stream::Batch,
        #[covariant]
        dependent: Chunks,
    }
);

type Chunks<'a> = Vec<Chunk<'a>>;

/// Checked bans, with the pool their lists are in.
struct Chunk<'a> {
    items: Vec<Item<'a>>,
    pool: Vec<Cow<'a, str>>,
}

fn span<'p, 'a>(pool: &'p [Cow<'a, str>], (start, len): Span) -> &'p [Cow<'a, str>] {
    &pool[start as usize..(start + len) as usize]
}

/// Checks and cleans up bans, in parallel.
struct Prep {
    /// Whether the file has fields only Plex files have, which means a ban's key isn't a name.
    plex: bool,
    json: bool,
    opts: Options,
    now: i64,
}

/// Runs a conversion: gives bans their labels and passes on warnings, in order, and writes the
/// result.
struct Converter<'w> {
    opts: Options,
    now: i64,
    det: Detector,
    labels: LabelSet,
    report: Report,
    max_warnings: usize,
    warnings: &'w mut dyn Warnings,
    /// Whether anything has been written.
    wrote: bool,
}

impl Prep {

    /// Reads a part's bans into a chunk.
    fn chunk<'a>(&self, r: Reader<'a>) -> Chunk<'a> {
        let mut pool = Vec::with_capacity(r.pool.len());
        let items = r.out.into_iter().map(|raw| self.prepare(raw, &r.pool, &mut pool)).collect();
        Chunk { items, pool }
    }

    /// Checks and cleans up a ban whose lists are in pool, putting its new lists in out.
    fn prepare<'a>(&self, raw: Raw<'a>, pool: &[Cow<'a, str>], out: &mut Vec<Cow<'a, str>>) -> Item<'a> {
        let ban: Ban<'a> = match raw {
            Raw::Ban(b) => b,
            Raw::Skipped(w) => return Item { name: Cow::Borrowed(""), warnings: vec![w], entry: None, expired: false },
        };
        let key = ban.key;
        // Whether a ban's key is its username depends on the format.
        let (mut key_ip, mut key_uuid, mut applied) = (None, None, None);
        if ban.key_may_name && !self.plex {
            if self.json && is_ip(&key) {
                key_ip = Some(key.clone());
            } else if self.json && normalize_uuid(&key).is_some() {
                key_uuid = Some(key.clone());
            } else if !ban.null_username {
                applied = Some(key.clone()).filter(|k| !k.is_empty());
            }
        }
        let (raw_users, raw_uuids, raw_ips) = (span(pool, ban.users), span(pool, ban.uuids), span(pool, ban.ips));
        let name = [Some(&key).filter(|k| !k.is_empty()), applied.as_ref(), raw_users.first(), key_uuid.as_ref(), raw_uuids.first(), key_ip.as_ref(), raw_ips.first()]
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
                warn(&mut item, ["skipped because it expired on ", &date].concat());
                item.expired = true;
                return item;
            }
            warn(&mut item, if e.unix < self.now {
                ["kept even though it expired on ", &date].concat()
            } else {
                ["was set to expire on ", &date, ", but Plex indefinite bans don't expire, so it's now permanent"].concat()
            });
        }

        let first_user = raw_users.first().filter(|_| raw_users.len() == 1);
        let start = out.len();
        match &applied {
            Some(a) => out.push(a.clone()),
            None => out.extend_from_slice(raw_users),
        }
        dedup(out, start, true);
        let users = (start as u32, (out.len() - start) as u32);

        let start = out.len();
        for raw in key_uuid.iter().chain(raw_uuids) {
            match normalize_uuid(raw) {
                Some(u) => out.push(rebase(raw, u)),
                None => warn(&mut item, format!("skipped invalid UUID {}", quote(raw))),
            }
        }
        dedup(out, start, false);
        let uuids = (start as u32, (out.len() - start) as u32);

        let start = out.len();
        for raw in key_ip.iter().chain(raw_ips) {
            let trimmed = normalize::trim(raw);
            match normalize_ip(trimmed) {
                Some((ip, changed)) => {
                    if changed {
                        warn(&mut item, format!("changed IP {} to {} so Plex accepts it", quote(trimmed), quote(&ip)));
                    }
                    out.push(rebase(raw, ip));
                }
                None if trimmed.is_empty() => {}
                None if self.opts.keep_invalid_ips => {
                    warn(&mut item, format!("kept invalid IP {} (Plex will skip it and log a warning)", quote(trimmed)));
                    out.push(rebase(raw, Cow::Borrowed(trimmed)));
                }
                None => warn(&mut item, format!("skipped IP {} because Plex can't read it", quote(trimmed))),
            }
        }
        dedup(out, start, false);
        let ips = (start as u32, (out.len() - start) as u32);

        if users.1 == 0 && uuids.1 == 0 && ips.1 == 0 {
            warn(&mut item, "skipped because it has no username, UUID, or valid IP".into());
            return item;
        }

        let candidate = if self.opts.numeric_labels {
            Cow::Borrowed("")
        } else if let Some(a) = applied.filter(|a| eq_fold(&key, a)) {
            a
        } else if let Some(u) = first_user.filter(|u| eq_fold(&key, u)) {
            u.clone()
        } else {
            [Some(&key).filter(|k| !k.is_empty()), raw_users.first(), key_uuid.as_ref(), raw_uuids.first()]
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

impl<'w> Converter<'w> {
    fn new(opts: Options, max_warnings: usize, warnings: &'w mut dyn Warnings) -> Self {
        Converter {
            opts,
            now: SystemTime::now().duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs() as i64),
            det: Detector::default(),
            labels: LabelSet::default(),
            report: Report { format: Format::Unknown, stats: Stats::default(), warnings: Vec::new(), warning_count: 0 },
            max_warnings,
            warnings,
            wrote: false,
        }
    }

    /// Converts src a batch at a time. While one batch is read and checked, on this thread, the
    /// one before is given labels and written, on another.
    fn stream(&mut self, src: &mut dyn Source, out: &mut dyn Output) -> Result<(), Error> {
        let mut input = Input::new(src)?;
        let mut det = Detector { json: input.json.is_some(), ..Detector::default() };
        let parts = rayon::current_num_threads() * 4;
        let (opts, now) = (self.opts, self.now);
        let mut plex_ahead = None;
        let res = std::thread::scope(|s| {
            let (tx, rx) = std::sync::mpsc::sync_channel::<Prepared>(0);
            let writer = s.spawn(|| {
                for mut batch in rx {
                    batch.with_dependent_mut(|_, chunks| {
                        let starts = self.claim(chunks).map_err(write_error)?;
                        self.emit(std::mem::take(chunks), starts, out)
                    })?;
                }
                Ok(())
            });
            let read = (|| {
                while let Some(batch) = input.next_batch(parts)? {
                    let batch = Prepared::try_new(batch, |batch| {
                        let readers = parse_batch(&batch.parts()?)?;
                        det = readers.iter().fold(det, |d, r| d.merge(r.det));
                        // A ban's key is its name unless the file turns out to be a Plex file, so
                        // look ahead for Plex's fields once there's a ban that depends on it.
                        let depends = || readers.iter().any(|r| r.out.iter().any(|raw| matches!(raw, Raw::Ban(b) if b.key_may_name)));
                        if !det.plex_fields && plex_ahead.is_none() && depends() {
                            plex_ahead = Some(input.plex_fields_ahead(|b| Ok(parse_batch(&b.parts()?)?.iter().any(|r| r.det.plex_fields)))?);
                        }
                        let prep = Prep { plex: det.plex_fields || plex_ahead == Some(true), json: det.json, opts, now };
                        Ok::<_, Error>(readers.into_par_iter().map(|r| prep.chunk(r)).collect())
                    })?;
                    if tx.send(batch).is_err() {
                        break; // the writer stopped
                    }
                }
                Ok(())
            })();
            drop(tx);
            // An error writing comes first, since it's what stopped the reading.
            writer.join().unwrap().and(read)
        });
        self.det = det;
        res
    }

    /// Converts the whole of src at once with the full YAML parser, for files that can't be read
    /// a batch at a time.
    fn whole(&mut self, src: &mut dyn Source, out: &mut dyn Output) -> Result<(), Error> {
        src.rewind()?;
        let mut data = Vec::new();
        src.read_to_end(&mut data)?;
        let text = String::from_utf8_lossy(data.strip_prefix(b"\xEF\xBB\xBF").unwrap_or(&data));
        let json = serde_json::from_str::<serde::de::IgnoredAny>(&text).is_ok();
        let node = full_yaml(&text, 1).map_err(|e| Error::Fail(format!("couldn't read the file as YAML or JSON: {e}")))?;
        let mut r = Reader::new(json, 0);
        r.root(node).map_err(Error::Fail)?;
        self.det = r.det;
        let prep = Prep { plex: r.det.plex_fields, json, opts: self.opts, now: self.now };
        let mut chunks = vec![prep.chunk(r)];
        let starts = self.claim(&mut chunks).map_err(write_error)?;
        self.emit(chunks, starts, out)
    }

    /// Writes a batch's bans, which claim has given labels.
    fn emit(&mut self, chunks: Vec<Chunk>, starts: Vec<usize>, out: &mut dyn Output) -> Result<(), Error> {
        let numeric = self.opts.numeric_labels;
        let rendered: Vec<String> = chunks.into_par_iter().zip(starts).map(|(chunk, start)| Converter::render(chunk, start, numeric)).collect();
        for r in rendered.iter().filter(|r| !r.is_empty()) {
            if !self.wrote && !self.opts.no_header {
                writeln!(out, "{}", render::PLEX_HEADER).map_err(write_error)?;
            }
            self.wrote = true;
            out.write_all(r.as_bytes()).map_err(write_error)?;
        }
        Ok(())
    }

    fn finish(&mut self, out: &mut dyn Output) -> Result<(), Error> {
        let w = write_error;
        if !self.wrote && !self.opts.no_header {
            out.write_all(render::PLEX_HEADER.as_bytes()).map_err(w)?;
        }
        out.flush().map_err(w)?;
        self.report.format = Format::detect(self.det);
        Ok(())
    }

    /// Gives each entry a unique label and passes on warnings, in order. It returns the index of
    /// each chunk's first entry.
    fn claim(&mut self, chunks: &mut [Chunk]) -> io::Result<Vec<usize>> {
        let mut starts = Vec::with_capacity(chunks.len());
        for chunk in chunks {
            starts.push(self.report.stats.entries);
            for item in &mut chunk.items {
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
                s.usernames += e.users.1 as usize;
                s.uuids += e.uuids.1 as usize;
                s.ips += e.ips.1 as usize;
            }
        }
        Ok(starts)
    }

    fn warn(&mut self, w: &Warning) -> io::Result<()> {
        self.report.warning_count += 1;
        self.warnings.warn(w)?;
        if self.report.warnings.len() < self.max_warnings {
            self.report.warnings.push(w.clone());
        }
        Ok(())
    }

    fn render(chunk: Chunk, mut index: usize, numeric: bool) -> String {
        let mut out = String::new();
        let pool = &chunk.pool;
        for e in chunk.items.iter().filter_map(|i| i.entry.as_ref()) {
            if index > 0 {
                out.push('\n');
            }
            let label = if numeric { Cow::Owned(index.to_string()) } else { Cow::Borrowed(&*e.label) };
            render::entry(&mut out, &label, &e.reason, &e.message, span(pool, e.users), span(pool, e.uuids), span(pool, e.ips));
            index += 1;
        }
        out
    }
}

/// The labels taken so far, as fingerprints in 16 open-addressing tables that grow by half when
/// they're three quarters full. A million labels take about 13 MB.
#[derive(Default)]
struct LabelSet {
    tables: [Vec<u64>; 16],
    counts: [usize; 16],
}

impl LabelSet {
    /// Adds a label's fingerprint, returning false if it was already there.
    fn insert(&mut self, h: u64) -> bool {
        let h = h | 1; // 0 marks an empty slot
        let shard = (h >> 60) as usize;
        if self.counts[shard] * 4 >= self.tables[shard].len() * 3 {
            let old = std::mem::take(&mut self.tables[shard]);
            self.tables[shard] = vec![0; (old.len() * 3 / 2).max(1024)];
            for h in old.into_iter().filter(|&h| h != 0) {
                Self::put(&mut self.tables[shard], h);
            }
        }
        let added = Self::put(&mut self.tables[shard], h);
        self.counts[shard] += usize::from(added);
        added
    }

    fn put(table: &mut [u64], h: u64) -> bool {
        let n = table.len();
        let mut i = ((((h >> 28) & 0xffff_ffff) * n as u64) >> 32) as usize;
        loop {
            match table[i] {
                0 => {
                    table[i] = h;
                    return true;
                }
                x if x == h => return false,
                _ => i = (i + 1) % n,
            }
        }
    }
}

/// A 64-bit hash of a label. Keeping these instead of the labels saves memory and time. Even
/// with a million labels, the chance that two share one is about 1 in 30 million.
fn fingerprint(label: &str) -> u64 {
    use std::hash::BuildHasher;
    foldhash::quality::FixedState::with_seed(0x1b87_3593).hash_one(label)
}

fn count_digits(n: usize) -> usize {
    n.to_string().len()
}

/// Removes repeats from items[start..], keeping the first of each. fold compares ignoring case.
fn dedup(items: &mut Vec<Cow<'_, str>>, start: usize, fold: bool) {
    if items.len() - start > 32 {
        let mut seen = FxHashSet::default();
        let mut tail = items.split_off(start);
        tail.retain(|i| seen.insert(if fold { i.to_lowercase() } else { i.to_string() }));
        items.append(&mut tail);
        return;
    }
    let mut i = start + 1;
    while i < items.len() {
        if items[start..i].iter().any(|o| *o == items[i] || (fold && eq_fold(o, &items[i]))) {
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

    fn write(&mut self, w: &Warning) {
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

impl Warnings for WarningLog {
    fn warn(&mut self, w: &Warning) -> io::Result<()> {
        self.write(w);
        Ok(())
    }
    fn restart(&mut self) {
        if self.file.take().is_some() {
            let _ = std::fs::remove_file(&self.path);
        }
        self.buffered.clear();
        self.error = None;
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
